package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

const (
	ProtocolVersion              = "2025-03-26"
	ServerName                   = "steam-cubus"
	ServerVersion                = "0.1.0"
	MinMCPTokenLen               = 16
	MaxMCPRequestBodyBytes int64 = 1 * 1024 * 1024 // 1 MiB
	MaxQueryChars                = 500
	MaxVisualImages              = 6
)

const serverInstructions = "Steam catalog multimodal discovery engine for steam.cubus.sh. " +
	"Search workflow: (1) clarify user preferences/constraints first; " +
	"(2) when a reference title is known, prefer find_similar_titles with channels=['text','visual','audio'] and include_valve_graph=true; " +
	"(3) use search_titles combining text_query + structured filters, add visual_query for art style/atmosphere or indie discovery, " +
	"and add audio_query ONLY when music/sound/audio mood is explicitly requested (omit audio_query for purely mechanical queries to avoid genre drift); " +
	"(4) verify top candidates with get_title_details (reviews/achievements/patch notes) and inspect_title_visuals (verified Steam CDN image URLs + store link) before recommending; " +
	"if your client environment has image-fetching or browser tools, open the returned Steam CDN screenshot/GIF URLs directly to inspect art style and UI; otherwise rely on visual_query/reviews and include the screenshot/store links for the user."

// ValidateBearerToken checks optional MCP_BEARER_TOKEN (empty = disabled fail-closed).
func ValidateBearerToken(raw string) (string, error) {
	tok := strings.TrimSpace(raw)
	if tok == "" {
		return "", nil
	}
	low := strings.ToLower(tok)
	if strings.HasPrefix(low, "replace-with-") || low == "changeme" || low == "change-me" {
		return "", errors.New("MCP_BEARER_TOKEN must not be a placeholder")
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] <= 0x20 || tok[i] >= 0x7F {
			return "", errors.New("MCP_BEARER_TOKEN must contain printable non-whitespace ASCII characters only")
		}
	}
	if len(tok) < MinMCPTokenLen {
		return "", fmt.Errorf("MCP_BEARER_TOKEN must be at least %d bytes", MinMCPTokenLen)
	}
	return tok, nil
}

// Deps configures the Streamable HTTP MCP handler.
type Deps struct {
	SearchEngine        search.Engine
	BearerToken         string
	OAuthVerifier       func(ctx context.Context, rawToken string) (bool, error)
	ResourceMetadataURL string
	PublicBaseURL       string
	AllowAnonymous      bool
	GlobalLimiter       *GlobalCostLimiter
	GetCrawlerStatus    func() models.CrawlerStatus
	GetEmbedderStatus   func() models.EmbedderStatus
}

// Handler serves JSON-RPC 2.0 Streamable HTTP MCP (2025-03-26) with global cost-based rate limiting.
type Handler struct {
	deps    Deps
	token   []byte
	limiter *GlobalCostLimiter
}

func NewHandler(deps Deps) (*Handler, error) {
	validated, err := ValidateBearerToken(deps.BearerToken)
	if err != nil {
		return nil, err
	}
	limiter := deps.GlobalLimiter
	if limiter == nil {
		limiter = NewGlobalCostLimiter(DefaultGlobalRatePerSec, DefaultGlobalBurst, nil)
	}
	return &Handler{
		deps:    deps,
		token:   []byte(validated),
		limiter: limiter,
	}, nil
}

// HealthStatus returns non-sensitive MCP auth mode and global rate-limit telemetry.
func (h *Handler) HealthStatus() HealthSnapshot {
	return HealthSnapshot{
		AllowAnonymous: h.deps.AllowAnonymous,
		RateLimit:      h.limiter.Snapshot(),
	}
}

func (h *Handler) enforceGlobalLimit(w http.ResponseWriter, method string, cost int) bool {
	if h.limiter == nil {
		return true
	}
	allowed, retryAfter := h.limiter.Allow(cost)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("Cache-Control", "no-store")
		writeJSONError(w, method, http.StatusTooManyRequests, "global rate limit exceeded; retry later")
		return false
	}
	return true
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type callToolResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if !h.deps.AllowAnonymous {
		// Fail closed if neither OAuth 2.1 nor static MCP_BEARER_TOKEN is configured.
		if len(h.token) == 0 && h.deps.OAuthVerifier == nil {
			writeJSONError(w, r.Method, http.StatusServiceUnavailable, "MCP endpoint is disabled (neither OAuth nor MCP_BEARER_TOKEN configured)")
			return
		}

		rawToken, hasBearer := extractBearerToken(r)
		authorized := false
		if hasBearer {
			if len(h.token) > 0 && constantTimeTokenEqual(rawToken, h.token) {
				authorized = true
			} else if h.deps.OAuthVerifier != nil {
				ok, err := h.deps.OAuthVerifier(r.Context(), rawToken)
				if err != nil {
					slog.Error("MCP OAuth token verification failed", "err", err)
					writeJSONError(w, r.Method, http.StatusInternalServerError, "authentication service error")
					return
				}
				authorized = ok
			}
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", h.wwwAuthenticateHeader())
			writeJSONError(w, r.Method, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
	}

	if r.Method == http.MethodGet {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		w.Header().Set("Allow", "POST, DELETE")
		writeJSONError(w, r.Method, http.StatusMethodNotAllowed, "GET SSE streams are not enabled on stateless MCP endpoint; use POST")
		return
	}
	if r.Method == http.MethodDelete {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		w.Header().Set("Allow", "POST, DELETE")
		writeJSONError(w, r.Method, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	raw, err := readBounded(r, MaxMCPRequestBodyBytes)
	if err != nil {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		if errors.Is(err, errTooLarge) {
			writeJSONError(w, r.Method, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, r.Method, http.StatusBadRequest, err.Error())
		return
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "Parse error: empty body"},
		})
		return
	}

	// Support JSON-RPC batch or single request.
	if trimmed[0] == '[' {
		var batch []rpcRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
			if !h.enforceGlobalLimit(w, r.Method, 1) {
				return
			}
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "Parse error"},
			})
			return
		}
		if len(batch) > 20 {
			if !h.enforceGlobalLimit(w, r.Method, 1) {
				return
			}
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "Batch size exceeds maximum of 20"},
			})
			return
		}
		totalCost := 0
		for _, req := range batch {
			totalCost += CostForRequest(req)
		}
		if !h.enforceGlobalLimit(w, r.Method, totalCost) {
			return
		}
		responses := make([]rpcResponse, 0, len(batch))
		for _, req := range batch {
			if resp, hasResp := h.handleOne(r.Context(), req); hasResp {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(responses)
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		if !h.enforceGlobalLimit(w, r.Method, 1) {
			return
		}
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "Parse error"},
		})
		return
	}

	if !h.enforceGlobalLimit(w, r.Method, CostForRequest(req)) {
		return
	}

	resp, hasResp := h.handleOne(r.Context(), req)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, http.StatusOK, resp)
}

func (h *Handler) handleOne(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	if req.JSONRPC != "2.0" || req.Method == "" {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      nonNullID(req.ID),
			Error:   &rpcError{Code: -32600, Message: "Invalid Request"},
		}, true
	}

	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	// Notifications (e.g. notifications/initialized, notifications/cancelled) expect 202 with no body.
	if isNotification || strings.HasPrefix(req.Method, "notifications/") {
		return rpcResponse{}, false
	}

	id := nonNullID(req.ID)
	switch req.Method {
	case "initialize":
		serverInfo := map[string]any{
			"name":    ServerName,
			"title":   "Steam Cubus",
			"version": ServerVersion,
		}
		if base := strings.TrimRight(strings.TrimSpace(h.deps.PublicBaseURL), "/"); strings.HasPrefix(strings.ToLower(base), "https://") {
			serverInfo["websiteUrl"] = base
			serverInfo["icons"] = []map[string]any{
				{"src": base + "/static/icons/icon-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}},
				{"src": base + "/static/icons/icon-512.png", "mimeType": "image/png", "sizes": []string{"512x512"}},
				{"src": base + "/static/icons/icon-light-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}, "theme": "light"},
				{"src": base + "/static/icons/icon-dark-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}, "theme": "dark"},
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo":   serverInfo,
				"instructions": serverInstructions,
			},
		}, true

	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  map[string]any{},
		}, true

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"tools": toolDefinitions(),
			},
		}, true

	case "tools/call":
		var callParams struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &callParams); err != nil || callParams.Name == "" {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: -32602, Message: "Invalid tools/call params"},
			}, true
		}
		result, rpcErr := h.dispatchTool(ctx, callParams.Name, callParams.Arguments)
		if rpcErr != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: rpcErr}, true
		}
		return rpcResponse{JSONRPC: "2.0", ID: id, Result: result}, true

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)},
		}, true
	}
}

func (h *Handler) dispatchTool(ctx context.Context, name string, rawArgs json.RawMessage) (callToolResult, *rpcError) {
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	start := time.Now()
	var (
		res   callToolResult
		attrs []any
	)
	switch name {
	case "search_titles":
		res, attrs = h.toolSearchTitles(ctx, rawArgs)
	case "find_similar_titles":
		res, attrs = h.toolFindSimilarTitles(ctx, rawArgs)
	case "get_title_details":
		res, attrs = h.toolGetTitleDetails(ctx, rawArgs)
	case "inspect_title_visuals":
		res, attrs = h.toolInspectTitleVisuals(ctx, rawArgs)
	case "get_catalog_stats":
		res, attrs = h.toolGetCatalogStats(ctx)
	default:
		return callToolResult{}, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool: %s", name)}
	}

	respBytes := 0
	for _, b := range res.Content {
		respBytes += len(b.Text) + len(b.Data)
	}
	logArgs := make([]any, 0, 8+len(attrs))
	logArgs = append(logArgs,
		"tool", name,
		"duration_ms", time.Since(start).Milliseconds(),
		"is_error", res.IsError,
		"response_bytes", respBytes,
	)
	logArgs = append(logArgs, attrs...)
	slog.Info("mcp tool call", logArgs...)
	return res, nil
}

func (h *Handler) toolSearchTitles(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		TextQuery          string   `json:"text_query"`
		VisualQuery        string   `json:"visual_query"`
		AudioQuery         string   `json:"audio_query"`
		Tags               []string `json:"tags"`
		HasKoreanSubtitles *bool    `json:"has_korean_subtitles"`
		HasKoreanAudio     *bool    `json:"has_korean_audio"`
		MinPlaytimeHours   *float64 `json:"min_playtime_hours"`
		MaxPlaytimeHours   *float64 `json:"max_playtime_hours"`
		MinReviews         *int     `json:"min_reviews"`
		MaxReviews         *int     `json:"max_reviews"`
		MinPositivePct     *int     `json:"min_positive_pct"`
		MaxPriceCents      *int     `json:"max_price_cents"`
		IsFree             *bool    `json:"is_free"`
		DeckVerified       *bool    `json:"deck_verified"`
		HasDemo            *bool    `json:"has_demo"`
		HasOST             *bool    `json:"has_ost"`
		ReleaseAfter       string   `json:"release_after"`
		ReleaseBefore      string   `json:"release_before"`
		ExcludeEarlyAccess bool     `json:"exclude_early_access"`
		ExcludeComingSoon  bool     `json:"exclude_coming_soon"`
		Limit              *int     `json:"limit"`
		Offset             *int     `json:"offset"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid search_titles arguments: %v", err)), nil
	}

	var relAfter, relBefore *models.DateOnly
	if strings.TrimSpace(args.ReleaseAfter) != "" {
		d, err := models.ParseDateOnly(args.ReleaseAfter)
		if err != nil {
			return toolError("release_after " + err.Error()), nil
		}
		relAfter = &d
	}
	if strings.TrimSpace(args.ReleaseBefore) != "" {
		d, err := models.ParseDateOnly(args.ReleaseBefore)
		if err != nil {
			return toolError("release_before " + err.Error()), nil
		}
		relBefore = &d
	}

	filters := &models.SearchFilters{
		Tags:               args.Tags,
		HasKoreanSubtitles: args.HasKoreanSubtitles,
		HasKoreanAudio:     args.HasKoreanAudio,
		MinPlaytimeHours:   args.MinPlaytimeHours,
		MaxPlaytimeHours:   args.MaxPlaytimeHours,
		MinReviews:         args.MinReviews,
		MaxReviews:         args.MaxReviews,
		MinPositivePct:     args.MinPositivePct,
		MaxPriceCents:      args.MaxPriceCents,
		IsFree:             args.IsFree,
		DeckVerified:       args.DeckVerified,
		HasDemo:            args.HasDemo,
		HasOST:             args.HasOST,
		ReleaseAfter:       relAfter,
		ReleaseBefore:      relBefore,
		ExcludeEarlyAccess: args.ExcludeEarlyAccess,
		ExcludeComingSoon:  args.ExcludeComingSoon,
	}
	if err := filters.NormalizeAndValidate(); err != nil {
		return toolError(err.Error()), nil
	}

	limit := 20
	if args.Limit != nil {
		limit = max(1, min(*args.Limit, search.MaxSearchLimit))
	}
	offset := 0
	if args.Offset != nil {
		offset = max(0, min(*args.Offset, search.MaxSearchOffset))
	}

	trace := &search.SearchTrace{}
	res, err := h.deps.SearchEngine.SearchTitles(search.WithSearchTrace(ctx, trace), search.SearchParams{
		TextQuery:   trimQuery(args.TextQuery),
		VisualQuery: trimQuery(args.VisualQuery),
		AudioQuery:  trimQuery(args.AudioQuery),
		Filters:     filters,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		slog.Error("MCP search_titles failed", "err", err)
		return toolError("search_titles failed"), []any{"filter_mode", trace.FilterMode, "gpu_ms", trace.GPUMS, "probe_ms", trace.ProbeMS, "db_ms", trace.DBMS}
	}
	return jsonTextResult(res), []any{
		"channels", strings.Join(res.ActiveChannels, ","),
		"filter_mode", trace.FilterMode,
		"filter_hits", trace.FilterHits,
		"gpu_ms", trace.GPUMS,
		"probe_ms", trace.ProbeMS,
		"db_ms", trace.DBMS,
		"hits", len(res.Hits),
		"total", res.Total,
		"warnings", len(res.Warnings),
	}
}

func (h *Handler) toolFindSimilarTitles(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppIDOrTitle      any      `json:"appid_or_title"`
		Channels          []string `json:"channels"`
		IncludeValveGraph *bool    `json:"include_valve_graph"`
		Limit             *int     `json:"limit"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid find_similar_titles arguments: %v", err)), nil
	}
	seedQuery, err := validateAppIDOrTitle(args.AppIDOrTitle)
	if err != nil {
		return toolError(err.Error()), nil
	}
	channels := args.Channels
	if channels == nil {
		channels = []string{"text", "visual", "audio"}
	}
	includeValve := true
	if args.IncludeValveGraph != nil {
		includeValve = *args.IncludeValveGraph
	}
	limit := 20
	if args.Limit != nil {
		limit = max(1, min(*args.Limit, search.MaxSearchLimit))
	}

	res, err := h.deps.SearchEngine.FindSimilarTitles(ctx, seedQuery, channels, includeValve, limit)
	if err != nil {
		slog.Error("MCP find_similar_titles failed", "err", err)
		return toolError("find_similar_titles failed"), nil
	}
	if res == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"query": seedQuery,
			"error": "Seed title not found in catalog.",
		}), []any{"found", false}
	}
	b, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["found"] = true
	return jsonTextResult(m), []any{
		"found", true,
		"seed_appid", res.SeedTitle.AppID,
		"channels", strings.Join(res.ActiveChannels, ","),
		"hits", len(res.Hits),
	}
}

func (h *Handler) toolGetTitleDetails(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppID any `json:"appid"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid get_title_details arguments: %v", err)), nil
	}
	appid, err := validateAppID(args.AppID)
	if err != nil {
		return toolError(err.Error()), nil
	}

	details, err := h.deps.SearchEngine.GetTitleDetails(ctx, appid)
	if err != nil {
		slog.Error("MCP get_title_details failed", "err", err)
		return toolError("get_title_details failed"), []any{"appid", appid}
	}
	if details == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"appid": appid,
			"error": "Title not found in catalog.",
		}), []any{"appid", appid, "found", false}
	}
	b, _ := json.Marshal(details)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["found"] = true
	return jsonTextResult(m), []any{"appid", appid, "found", true}
}

func (h *Handler) toolInspectTitleVisuals(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppID     any  `json:"appid"`
		MaxImages *int `json:"max_images"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid inspect_title_visuals arguments: %v", err)), nil
	}
	appid, err := validateAppID(args.AppID)
	if err != nil {
		return toolError(err.Error()), nil
	}
	maxImgs := 4
	if args.MaxImages != nil {
		maxImgs = max(1, min(*args.MaxImages, MaxVisualImages))
	}

	assets, err := h.deps.SearchEngine.GetTitleVisualURLs(ctx, appid, maxImgs)
	if err != nil {
		slog.Error("MCP inspect_title_visuals DB lookup failed", "err", err)
		return toolError("failed to lookup visual assets"), []any{"appid", appid}
	}
	storeURL := fmt.Sprintf("https://store.steampowered.com/app/%d/", appid)
	if len(assets) == 0 {
		return jsonTextResult(map[string]any{
			"appid":           appid,
			"found":           false,
			"store_url":       storeURL,
			"images_returned": 0,
			"images":          []map[string]any{},
			"message":         "No verified Steam CDN visual assets found for this appid.",
		}), []any{"appid", appid, "images", 0}
	}

	images := make([]map[string]any, 0, len(assets))
	for i, asset := range assets {
		images = append(images, map[string]any{
			"index": i,
			"kind":  asset.Kind,
			"url":   asset.URL,
		})
	}
	return jsonTextResult(map[string]any{
		"appid":           appid,
		"found":           true,
		"store_url":       storeURL,
		"images_returned": len(images),
		"images":          images,
	}), []any{"appid", appid, "images", len(images)}
}

func (h *Handler) toolGetCatalogStats(ctx context.Context) (callToolResult, []any) {
	cs := models.CrawlerStatus{Phase: "idle"}
	if h.deps.GetCrawlerStatus != nil {
		cs = h.deps.GetCrawlerStatus()
	}
	es := models.EmbedderStatus{}
	if h.deps.GetEmbedderStatus != nil {
		es = h.deps.GetEmbedderStatus()
	}
	stats, err := h.deps.SearchEngine.GetCatalogStats(ctx, cs, es)
	if err != nil {
		slog.Error("MCP get_catalog_stats failed", "err", err)
		return toolError("get_catalog_stats failed"), nil
	}
	return jsonTextResult(stats), []any{"total_titles", stats.TotalTitles}
}

func validateAppID(v any) (int64, error) {
	switch n := v.(type) {
	case json.Number:
		s := n.String()
		if strings.ContainsAny(s, ".eE") {
			return 0, errors.New("appid must be an integer")
		}
		iv, err := strconv.ParseInt(s, 10, 64)
		if err != nil || iv < 1 || iv > models.MaxPGInt32 {
			return 0, fmt.Errorf("appid must be between 1 and %d", models.MaxPGInt32)
		}
		return iv, nil
	case int64:
		if n < 1 || n > models.MaxPGInt32 {
			return 0, fmt.Errorf("appid must be between 1 and %d", models.MaxPGInt32)
		}
		return n, nil
	default:
		return 0, errors.New("appid must be an integer")
	}
}

func validateAppIDOrTitle(v any) (string, error) {
	switch x := v.(type) {
	case json.Number:
		id, err := validateAppID(x)
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(id, 10), nil
	case string:
		cleaned := strings.TrimSpace(x)
		if cleaned == "" {
			return "", errors.New("appid_or_title must not be empty")
		}
		if iv, err := strconv.ParseInt(cleaned, 10, 64); err == nil {
			if iv < 1 || iv > models.MaxPGInt32 {
				return "", fmt.Errorf("appid must be between 1 and %d", models.MaxPGInt32)
			}
			return strconv.FormatInt(iv, 10), nil
		}
		return trimQuery(cleaned), nil
	default:
		return "", errors.New("appid_or_title must be an integer appid or a title string")
	}
}

func trimQuery(s string) string {
	cleaned := strings.TrimSpace(s)
	if len([]rune(cleaned)) > MaxQueryChars {
		return string([]rune(cleaned)[:MaxQueryChars])
	}
	return cleaned
}

func toolError(msg string) callToolResult {
	return callToolResult{
		Content: []contentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func jsonTextResult(v any) callToolResult {
	b, _ := json.Marshal(v)
	return callToolResult{
		Content: []contentBlock{{Type: "text", Text: string(b)}},
	}
}

func (h *Handler) wwwAuthenticateHeader() string {
	if meta := strings.TrimSpace(h.deps.ResourceMetadataURL); meta != "" {
		return fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", meta, "steam:read")
	}
	return `Bearer realm="steam-mcp"`
}

func extractBearerToken(r *http.Request) (string, bool) {
	authHeaders := r.Header.Values("Authorization")
	if len(authHeaders) != 1 {
		return "", false
	}
	parts := strings.Fields(authHeaders[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

func constantTimeTokenEqual(raw string, expected []byte) bool {
	got := []byte(raw)
	return len(got) == len(expected) && subtle.ConstantTimeCompare(got, expected) == 1
}

var errTooLarge = errors.New("request body too large")

func readBounded(r *http.Request, maxBytes int64) ([]byte, error) {
	if clVals := r.Header.Values("Content-Length"); len(clVals) > 1 {
		return nil, errors.New("invalid Content-Length header")
	} else if len(clVals) == 1 {
		n, err := strconv.ParseInt(strings.TrimSpace(clVals[0]), 10, 64)
		if err != nil || n < 0 {
			return nil, errors.New("invalid Content-Length header")
		}
		if n > maxBytes {
			return nil, errTooLarge
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, errors.New("failed to read request body")
	}
	if int64(len(raw)) > maxBytes {
		return nil, errTooLarge
	}
	return raw, nil
}

func nonNullID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func writeRPC(w http.ResponseWriter, status int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func writeJSONError(w http.ResponseWriter, method string, status int, message string) {
	body, _ := json.Marshal(map[string]string{"error": message})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "search_titles",
			"description": "Hybrid 3-channel (Text, Visual, Audio) + FTS + structured filter search across Steam Titles.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text_query":           map[string]any{"type": "string", "maxLength": MaxQueryChars},
					"visual_query":         map[string]any{"type": "string", "maxLength": MaxQueryChars},
					"audio_query":          map[string]any{"type": "string", "maxLength": MaxQueryChars},
					"tags":                 map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"has_korean_subtitles": map[string]any{"type": "boolean"},
					"has_korean_audio":     map[string]any{"type": "boolean"},
					"min_playtime_hours":   map[string]any{"type": "number", "minimum": 0},
					"max_playtime_hours":   map[string]any{"type": "number", "minimum": 0},
					"min_reviews":          map[string]any{"type": "integer", "minimum": 0},
					"max_reviews":          map[string]any{"type": "integer", "minimum": 0},
					"min_positive_pct":     map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
					"max_price_cents":      map[string]any{"type": "integer", "minimum": 0},
					"is_free":              map[string]any{"type": "boolean"},
					"deck_verified":        map[string]any{"type": "boolean"},
					"has_demo":             map[string]any{"type": "boolean"},
					"has_ost":              map[string]any{"type": "boolean"},
					"release_after":        map[string]any{"type": "string", "description": "ISO YYYY-MM-DD"},
					"release_before":       map[string]any{"type": "string", "description": "ISO YYYY-MM-DD"},
					"exclude_early_access": map[string]any{"type": "boolean"},
					"exclude_coming_soon":  map[string]any{"type": "boolean"},
					"limit":                map[string]any{"type": "integer", "minimum": 1, "maximum": search.MaxSearchLimit},
					"offset":               map[string]any{"type": "integer", "minimum": 0, "maximum": search.MaxSearchOffset},
				},
			},
		},
		{
			"name":        "find_similar_titles",
			"description": "Find Steam Titles similar to a seed AppID or Title name across Search Channels and Valve's graph.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"appid_or_title"},
				"properties": map[string]any{
					"appid_or_title":      map[string]any{"description": "Integer Steam AppID or Title name string"},
					"channels":            map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"text", "visual", "audio"}}},
					"include_valve_graph": map[string]any{"type": "boolean"},
					"limit":               map[string]any{"type": "integer", "minimum": 1, "maximum": search.MaxSearchLimit},
				},
			},
		},
		{
			"name":        "get_title_details",
			"description": "Retrieve full Signals for a Steam Title: metadata, tags, EN/KO/negative reviews, achievements, patch notes.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"appid"},
				"properties": map[string]any{
					"appid": map[string]any{"type": "integer", "minimum": 1},
				},
			},
		},
		{
			"name":        "inspect_title_visuals",
			"description": "Return verified Steam CDN screenshot/GIF/header URLs and the Steam store link for a title. If your client environment can fetch/view image URLs directly, open them to inspect art style and UI.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"appid"},
				"properties": map[string]any{
					"appid":      map[string]any{"type": "integer", "minimum": 1},
					"max_images": map[string]any{"type": "integer", "minimum": 1, "maximum": MaxVisualImages},
				},
			},
		},
		{
			"name":        "get_catalog_stats",
			"description": "Return Steam catalog coverage across Signals, Search Channels, and worker telemetry.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}
