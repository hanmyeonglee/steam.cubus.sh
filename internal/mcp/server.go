package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

const (
	ProtocolVersion               = "2025-03-26"
	ServerName                    = "steam-cubus"
	ServerVersion                 = "0.1.0"
	MinMCPTokenLen                = 16
	MaxMCPRequestBodyBytes  int64 = 1 * 1024 * 1024 // 1 MiB
	MaxQueryChars                 = 500
	MaxVisualImages               = 6
	MaxVisualDownloadBytes  int64 = 10 * 1024 * 1024 // 10 MiB
	MaxVisualEdgePx               = 1024
	MaxEncodedImageBytes          = 512 * 1024      // 512 KiB
	MaxTotalVisualBytes           = 2 * 1024 * 1024 // 2 MiB
	InspectVisualsTimeout         = 30 * time.Second
	MaxConcurrentVisualInspections = 4
)

const serverInstructions = "Steam catalog multimodal discovery engine for steam.cubus.sh. " +
	"Search workflow: (1) clarify user preferences/constraints first; " +
	"(2) when a reference title is known, prefer find_similar_titles with channels=['text','visual','audio'] and include_valve_graph=true; " +
	"(3) use search_titles combining text_query + structured filters, add visual_query for art style/atmosphere or indie discovery, " +
	"and add audio_query ONLY when music/sound/audio mood is explicitly requested (omit audio_query for purely mechanical queries to avoid genre drift); " +
	"(4) verify top candidates with get_title_details (reviews/achievements/patch notes) and inspect_title_visuals (screenshots/GIFs) before recommending."

// MediaDownloader abstracts Steam CDN fetching for inspect_title_visuals.
type MediaDownloader interface {
	FetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error)
}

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
	MediaFetcher        MediaDownloader
	BearerToken         string
	OAuthVerifier       func(ctx context.Context, rawToken string) (bool, error)
	ResourceMetadataURL string
	GetCrawlerStatus    func() models.CrawlerStatus
	GetEmbedderStatus   func() models.EmbedderStatus
}

// Handler serves JSON-RPC 2.0 Streamable HTTP MCP (2025-03-26) with fail-closed Bearer auth.
type Handler struct {
	deps      Deps
	token     []byte
	visualSem chan struct{}
}

func NewHandler(deps Deps) (*Handler, error) {
	validated, err := ValidateBearerToken(deps.BearerToken)
	if err != nil {
		return nil, err
	}
	return &Handler{
		deps:      deps,
		token:     []byte(validated),
		visualSem: make(chan struct{}, MaxConcurrentVisualInspections),
	}, nil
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

	if r.Method == http.MethodGet {
		w.Header().Set("Allow", "POST, DELETE")
		writeJSONError(w, r.Method, http.StatusMethodNotAllowed, "GET SSE streams are not enabled on stateless MCP endpoint; use POST")
		return
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, DELETE")
		writeJSONError(w, r.Method, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	raw, err := readBounded(r, MaxMCPRequestBodyBytes)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeJSONError(w, r.Method, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, r.Method, http.StatusBadRequest, err.Error())
		return
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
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
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "Parse error"},
			})
			return
		}
		if len(batch) > 20 {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "Batch size exceeds maximum of 20"},
			})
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
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "Parse error"},
		})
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
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    ServerName,
					"version": ServerVersion,
				},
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
	switch name {
	case "search_titles":
		return h.toolSearchTitles(ctx, rawArgs), nil
	case "find_similar_titles":
		return h.toolFindSimilarTitles(ctx, rawArgs), nil
	case "get_title_details":
		return h.toolGetTitleDetails(ctx, rawArgs), nil
	case "inspect_title_visuals":
		return h.toolInspectTitleVisuals(ctx, rawArgs), nil
	case "get_catalog_stats":
		return h.toolGetCatalogStats(ctx), nil
	default:
		return callToolResult{}, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool: %s", name)}
	}
}

func (h *Handler) toolSearchTitles(ctx context.Context, rawArgs json.RawMessage) callToolResult {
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
		return toolError(fmt.Sprintf("invalid search_titles arguments: %v", err))
	}

	var relAfter, relBefore *models.DateOnly
	if strings.TrimSpace(args.ReleaseAfter) != "" {
		d, err := models.ParseDateOnly(args.ReleaseAfter)
		if err != nil {
			return toolError("release_after " + err.Error())
		}
		relAfter = &d
	}
	if strings.TrimSpace(args.ReleaseBefore) != "" {
		d, err := models.ParseDateOnly(args.ReleaseBefore)
		if err != nil {
			return toolError("release_before " + err.Error())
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
		return toolError(err.Error())
	}

	limit := 20
	if args.Limit != nil {
		limit = max(1, min(*args.Limit, search.MaxSearchLimit))
	}
	offset := 0
	if args.Offset != nil {
		offset = max(0, min(*args.Offset, search.MaxSearchOffset))
	}

	res, err := h.deps.SearchEngine.SearchTitles(ctx, search.SearchParams{
		TextQuery:   trimQuery(args.TextQuery),
		VisualQuery: trimQuery(args.VisualQuery),
		AudioQuery:  trimQuery(args.AudioQuery),
		Filters:     filters,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		slog.Error("MCP search_titles failed", "err", err)
		return toolError("search_titles failed")
	}
	return jsonTextResult(res)
}

func (h *Handler) toolFindSimilarTitles(ctx context.Context, rawArgs json.RawMessage) callToolResult {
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
		return toolError(fmt.Sprintf("invalid find_similar_titles arguments: %v", err))
	}
	seedQuery, err := validateAppIDOrTitle(args.AppIDOrTitle)
	if err != nil {
		return toolError(err.Error())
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
		return toolError("find_similar_titles failed")
	}
	if res == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"query": seedQuery,
			"error": "Seed title not found in catalog.",
		})
	}
	b, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["found"] = true
	return jsonTextResult(m)
}

func (h *Handler) toolGetTitleDetails(ctx context.Context, rawArgs json.RawMessage) callToolResult {
	var args struct {
		AppID any `json:"appid"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid get_title_details arguments: %v", err))
	}
	appid, err := validateAppID(args.AppID)
	if err != nil {
		return toolError(err.Error())
	}

	details, err := h.deps.SearchEngine.GetTitleDetails(ctx, appid)
	if err != nil {
		slog.Error("MCP get_title_details failed", "err", err)
		return toolError("get_title_details failed")
	}
	if details == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"appid": appid,
			"error": "Title not found in catalog.",
		})
	}
	b, _ := json.Marshal(details)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["found"] = true
	return jsonTextResult(m)
}

func (h *Handler) toolInspectTitleVisuals(ctx context.Context, rawArgs json.RawMessage) callToolResult {
	var args struct {
		AppID     any  `json:"appid"`
		MaxImages *int `json:"max_images"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return toolError(fmt.Sprintf("invalid inspect_title_visuals arguments: %v", err))
	}
	appid, err := validateAppID(args.AppID)
	if err != nil {
		return toolError(err.Error())
	}
	maxImgs := 4
	if args.MaxImages != nil {
		maxImgs = max(1, min(*args.MaxImages, MaxVisualImages))
	}

	assets, err := h.deps.SearchEngine.GetTitleVisualURLs(ctx, appid, maxImgs)
	if err != nil {
		slog.Error("MCP inspect_title_visuals DB lookup failed", "err", err)
		return toolError("failed to lookup visual assets")
	}
	if len(assets) == 0 {
		return jsonTextResult(map[string]any{
			"appid":           appid,
			"found":           false,
			"images_returned": 0,
			"message":         "No verified Steam CDN visual assets found for this appid.",
		})
	}

	inspectCtx, cancel := context.WithTimeout(ctx, InspectVisualsTimeout)
	defer cancel()

	// Acquire bounded concurrency semaphore.
	select {
	case h.visualSem <- struct{}{}:
		defer func() { <-h.visualSem }()
	case <-inspectCtx.Done():
		return toolError("visual inspection queue timeout")
	}

	imageBlocks := make([]contentBlock, 0, len(assets))
	includedMeta := make([]map[string]any, 0, len(assets))
	skippedMeta := make([]map[string]string, 0)
	totalEncoded := 0

	for _, asset := range assets {
		if totalEncoded >= MaxTotalVisualBytes {
			skippedMeta = append(skippedMeta, map[string]string{"kind": asset.Kind, "url": asset.URL, "reason": "payload_budget_exceeded"})
			continue
		}
		if inspectCtx.Err() != nil {
			skippedMeta = append(skippedMeta, map[string]string{"kind": asset.Kind, "url": asset.URL, "reason": "inspection_timeout"})
			continue
		}

		rawBytes, _, fetchErr := h.deps.MediaFetcher.FetchBytes(inspectCtx, asset.URL, MaxVisualDownloadBytes)
		if fetchErr != nil {
			reason := fetchErr.Error()
			if inspectCtx.Err() != nil {
				reason = "inspection_timeout"
			} else if len(reason) > 180 {
				reason = reason[:180]
			}
			skippedMeta = append(skippedMeta, map[string]string{"kind": asset.Kind, "url": asset.URL, "reason": reason})
			continue
		}

		prep, decErr := media.PrepareVisualImage(rawBytes, MaxVisualEdgePx, MaxEncodedImageBytes)
		if decErr != nil {
			reason := decErr.Error()
			if len(reason) > 180 {
				reason = reason[:180]
			}
			skippedMeta = append(skippedMeta, map[string]string{"kind": asset.Kind, "url": asset.URL, "reason": reason})
			continue
		}

		if totalEncoded+len(prep.JPEGBytes) > MaxTotalVisualBytes {
			skippedMeta = append(skippedMeta, map[string]string{"kind": asset.Kind, "url": asset.URL, "reason": "payload_budget_exceeded"})
			continue
		}

		totalEncoded += len(prep.JPEGBytes)
		includedMeta = append(includedMeta, map[string]any{
			"index":           len(imageBlocks),
			"kind":            asset.Kind,
			"url":             asset.URL,
			"width":           prep.Width,
			"height":          prep.Height,
			"original_format": prep.OriginalFormat,
			"encoded_bytes":   len(prep.JPEGBytes),
		})
		imageBlocks = append(imageBlocks, contentBlock{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(prep.JPEGBytes),
			MimeType: "image/jpeg",
		})
	}

	summary := map[string]any{
		"appid":               appid,
		"found":               true,
		"images_returned":     len(imageBlocks),
		"total_encoded_bytes": totalEncoded,
		"images":              includedMeta,
		"skipped":             skippedMeta,
	}
	summaryBytes, _ := json.Marshal(summary)
	blocks := make([]contentBlock, 0, 1+len(imageBlocks))
	blocks = append(blocks, contentBlock{Type: "text", Text: string(summaryBytes)})
	blocks = append(blocks, imageBlocks...)
	return callToolResult{Content: blocks}
}

func (h *Handler) toolGetCatalogStats(ctx context.Context) callToolResult {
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
		return toolError("get_catalog_stats failed")
	}
	return jsonTextResult(stats)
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
			"description": "Fetch verified Steam CDN screenshots/GIFs (SSRF-safe, downscaled <=1024px) for visual inspection.",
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
