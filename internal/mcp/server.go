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
	"unicode"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

const (
	ProtocolVersion              = "2025-11-25"
	LatestProtocolVersion        = "2026-07-28"
	ServerName                   = "steamcp"
	ServerVersion                = "0.1.0"
	MinMCPTokenLen               = 16
	MaxMCPRequestBodyBytes int64 = 1 * 1024 * 1024 // 1 MiB
	MaxBatchSize                 = 20
	MaxQueryChars                = 500
	MaxVisualImages              = 6
	BatchTimeout                 = 55 * time.Second
	SearchToolTimeout            = 25 * time.Second
	LookupToolTimeout            = 10 * time.Second
	DefaultMaxInFlight           = 32
	maxReflectedNameRunes        = 64
)

// SupportedProtocolVersions lists MCP protocol revisions accepted by /mcp in newest-first order.
var SupportedProtocolVersions = []string{
	"2026-07-28",
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
}

func isSupportedProtocolVersion(v string) bool {
	for _, s := range SupportedProtocolVersions {
		if v == s {
			return true
		}
	}
	return false
}

func negotiateProtocolVersion(requested, fallback string) string {
	cleaned := strings.TrimSpace(requested)
	if isSupportedProtocolVersion(cleaned) {
		return cleaned
	}
	return fallback
}

// ToolAnnotations declares MCP behavioral hints so clients can auto-approve read-only tools.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// ToolDescriptor describes an MCP tool for both tools/list and public discovery documents.
type ToolDescriptor struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description"`
	Cost         int              `json:"-"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
}

const serverInstructions = "Steam catalog multimodal discovery engine for steam.cubus.sh. " +
	"Load the bundled `steamcp-discovery` skill (skill://steamcp-discovery/SKILL.md) for the full 4-phase workflow (clarify + web research -> multi-angle recall -> review/visual verification -> structured recommendation). " +
	"Quick rules: prefer find_similar_titles when a reference title is known; use visual_query for art style/atmosphere; " +
	"add audio_query ONLY when music/sound mood is explicitly requested (omit for purely mechanical queries); " +
	"always verify finalists with get_title_details and inspect_title_visuals."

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
	UnauthLimiter       *auth.Limiter
	MaxInFlight         int
	IsMaintenance       func() bool
	GetCrawlerStatus    func() models.CrawlerStatus
	GetEmbedderStatus   func() models.EmbedderStatus
}

// Handler serves JSON-RPC 2.0 Streamable HTTP MCP (2025-03-26) with global cost-based rate limiting.
type Handler struct {
	deps          Deps
	token         []byte
	limiter       *GlobalCostLimiter
	unauthLimiter *auth.Limiter
	inFlight      chan struct{}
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
	unauthLimiter := deps.UnauthLimiter
	if !deps.AllowAnonymous && unauthLimiter == nil {
		unauthLimiter = auth.NewLimiter(20, 20)
	}
	maxInFlight := deps.MaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = DefaultMaxInFlight
	}
	return &Handler{
		deps:          deps,
		token:         []byte(validated),
		limiter:       limiter,
		unauthLimiter: unauthLimiter,
		inFlight:      make(chan struct{}, maxInFlight),
	}, nil
}

// HealthStatus returns non-sensitive MCP auth mode and global rate-limit telemetry.
func (h *Handler) HealthStatus() HealthSnapshot {
	return HealthSnapshot{
		AllowAnonymous: h.deps.AllowAnonymous,
		RateLimit:      h.limiter.Snapshot(),
	}
}

func (h *Handler) checkPreReadAdmission(w http.ResponseWriter, method string) bool {
	if h.limiter == nil {
		return true
	}
	if saturated, retryAfter := h.limiter.RejectIfSaturated(); saturated {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("Cache-Control", "no-store")
		writeRPCError(w, method, http.StatusTooManyRequests, -32029, "global rate limit exceeded; retry later")
		return false
	}
	return true
}

func (h *Handler) enforceGlobalLimit(w http.ResponseWriter, method string, cost int) bool {
	if h.limiter == nil {
		return true
	}
	allowed, retryAfter := h.limiter.Allow(cost)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("Cache-Control", "no-store")
		writeRPCError(w, method, http.StatusTooManyRequests, -32029, "global rate limit exceeded; retry later")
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
	Content           []contentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// Pause public MCP during the daily 00:00 UTC exclusive batch embedding window.
	if h.deps.IsMaintenance != nil && h.deps.IsMaintenance() {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("Cache-Control", "no-store")
		writeRPCError(w, r.Method, http.StatusServiceUnavailable, -32000, "daily catalog embedding maintenance in progress (00:00 UTC); retry shortly")
		return
	}

	// Hard-cap concurrent in-flight MCP requests before auth checks or body reads.
	if h.inFlight != nil {
		select {
		case h.inFlight <- struct{}{}:
			defer func() { <-h.inFlight }()
		default:
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Cache-Control", "no-store")
			writeRPCError(w, r.Method, http.StatusServiceUnavailable, -32000, "server busy: too many concurrent MCP requests; retry later")
			return
		}
	}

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
				ipKey := auth.RateLimitIPKey(auth.ExtractClientIP(r))
				if h.unauthLimiter != nil && h.unauthLimiter.IsThrottled(ipKey) {
					w.Header().Set("Retry-After", "60")
					writeRPCError(w, r.Method, http.StatusTooManyRequests, -32029, "too many authentication failures; retry later")
					return
				}
				if h.limiter != nil && h.limiter.PeekAvailable() < 1 {
					if !h.checkPreReadAdmission(w, r.Method) {
						return
					}
				}
				ok, err := h.deps.OAuthVerifier(r.Context(), rawToken)
				if err != nil {
					logToolFailure("MCP OAuth token verification failed", err)
					writeJSONError(w, r.Method, http.StatusInternalServerError, "authentication service error")
					return
				}
				if !ok && h.unauthLimiter != nil {
					h.unauthLimiter.Allow(ipKey)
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

	reqProto := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	if reqProto != "" {
		if !isSupportedProtocolVersion(reqProto) {
			writeRPCError(w, r.Method, http.StatusBadRequest, -32600, "Unsupported MCP-Protocol-Version header")
			return
		}
		w.Header().Set("MCP-Protocol-Version", reqProto)
	}

	// Shed saturated bursts before allocating up to MaxMCPRequestBodyBytes.
	if !h.checkPreReadAdmission(w, r.Method) {
		return
	}

	raw, err := readBounded(w, r, MaxMCPRequestBodyBytes)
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

	// Support JSON-RPC batch only for legacy 2025-03-26 / unversioned clients (removed in 2025-06-18).
	if trimmed[0] == '[' {
		if reqProto != "" && reqProto != "2025-03-26" {
			writeRPCError(w, r.Method, http.StatusBadRequest, -32600, "JSON-RPC batching was removed in MCP 2025-06-18; send individual requests")
			return
		}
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
		if len(batch) > MaxBatchSize {
			if !h.enforceGlobalLimit(w, r.Method, 1) {
				return
			}
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("Batch size exceeds maximum of %d", MaxBatchSize)},
			})
			return
		}
		totalCost := 0
		for _, req := range batch {
			totalCost += CostForRequest(req)
		}
		if h.limiter != nil && totalCost > h.limiter.Capacity() {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "Batch cost exceeds global rate-limit burst capacity"},
			})
			return
		}
		if !h.enforceGlobalLimit(w, r.Method, totalCost) {
			return
		}
		batchCtx, cancelBatch := context.WithTimeout(r.Context(), BatchTimeout)
		defer cancelBatch()
		responses := make([]rpcResponse, 0, len(batch))
		for _, req := range batch {
			if err := batchCtx.Err(); err != nil {
				if len(bytes.TrimSpace(req.ID)) > 0 && !strings.HasPrefix(req.Method, "notifications/") {
					msg := "Request canceled"
					if errors.Is(err, context.DeadlineExceeded) {
						msg = "Batch deadline exceeded"
					}
					responses = append(responses, rpcResponse{
						JSONRPC: "2.0",
						ID:      nonNullID(req.ID),
						Error:   &rpcError{Code: -32000, Message: msg},
					})
				}
				continue
			}
			if resp, hasResp := h.handleOne(batchCtx, req); hasResp {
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

	reqCost := CostForRequest(req)
	if h.limiter != nil && reqCost > h.limiter.Capacity() {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nonNullID(req.ID),
			Error:   &rpcError{Code: -32600, Message: "Request cost exceeds global rate-limit burst capacity"},
		})
		return
	}
	if !h.enforceGlobalLimit(w, r.Method, reqCost) {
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
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &initParams)
		}
		negotiated := negotiateProtocolVersion(initParams.ProtocolVersion, ProtocolVersion)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": negotiated,
				"capabilities":    h.serverCapabilities(),
				"serverInfo":      h.serverInfo(),
				"instructions":    serverInstructions,
			},
		}, true

	case "server/discover":
		var discoverParams struct {
			Meta map[string]any `json:"_meta"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &discoverParams)
		}
		requested, _ := discoverParams.Meta["io.modelcontextprotocol/protocolVersion"].(string)
		negotiated := negotiateProtocolVersion(requested, LatestProtocolVersion)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"resultType":      "complete",
				"protocolVersion": negotiated,
				"capabilities":    h.serverCapabilities(),
				"serverInfo":      h.serverInfo(),
				"instructions":    serverInstructions,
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
			Result:  cachedToolsListResult,
		}, true

	case "skills/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  cachedSkillsListResult,
		}, true

	case "skills/get":
		res, rpcErr := handleSkillsGet(req.Params)
		if rpcErr != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: rpcErr}, true
		}
		return rpcResponse{JSONRPC: "2.0", ID: id, Result: res}, true

	case "resources/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  cachedResourcesListResult,
		}, true

	case "resources/read":
		res, rpcErr := handleResourcesRead(req.Params)
		if rpcErr != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: rpcErr}, true
		}
		return rpcResponse{JSONRPC: "2.0", ID: id, Result: res}, true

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
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", truncateLabel(req.Method, maxReflectedNameRunes))},
		}, true
	}
}

func (h *Handler) serverInfo() map[string]any {
	info := map[string]any{
		"name":    ServerName,
		"title":   "STEAMCP",
		"version": ServerVersion,
	}
	if base := strings.TrimRight(strings.TrimSpace(h.deps.PublicBaseURL), "/"); strings.HasPrefix(strings.ToLower(base), "https://") {
		info["websiteUrl"] = base
		info["icons"] = []map[string]any{
			{"src": base + "/static/icons/icon-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}},
			{"src": base + "/static/icons/icon-512.png", "mimeType": "image/png", "sizes": []string{"512x512"}},
			{"src": base + "/static/icons/icon-light-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}, "theme": "light"},
			{"src": base + "/static/icons/icon-dark-128.png", "mimeType": "image/png", "sizes": []string{"128x128"}, "theme": "dark"},
		}
	}
	return info
}

func (h *Handler) serverCapabilities() map[string]any {
	return map[string]any{
		"tools":     map[string]any{"listChanged": false},
		"resources": map[string]any{"subscribe": false, "listChanged": false},
		"extensions": map[string]any{
			SkillsExtensionID: map[string]any{},
		},
	}
}

func toolTimeout(name string) time.Duration {
	switch name {
	case "search_titles", "find_similar_titles":
		return SearchToolTimeout
	default:
		return LookupToolTimeout
	}
}

func (h *Handler) dispatchTool(ctx context.Context, name string, rawArgs json.RawMessage) (callToolResult, *rpcError) {
	switch name {
	case "search_titles", "find_similar_titles", "get_title_details", "inspect_title_visuals", "get_catalog_stats":
	default:
		return callToolResult{}, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool: %s", truncateLabel(name, maxReflectedNameRunes))}
	}
	if h.deps.SearchEngine == nil {
		return toolError("search engine unavailable"), nil
	}
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage("{}")
	}

	toolCtx, cancel := context.WithTimeout(ctx, toolTimeout(name))
	defer cancel()

	start := time.Now()
	var (
		res   callToolResult
		attrs []any
	)
	switch name {
	case "search_titles":
		res, attrs = h.toolSearchTitles(toolCtx, rawArgs)
	case "find_similar_titles":
		res, attrs = h.toolFindSimilarTitles(toolCtx, rawArgs)
	case "get_title_details":
		res, attrs = h.toolGetTitleDetails(toolCtx, rawArgs)
	case "inspect_title_visuals":
		res, attrs = h.toolInspectTitleVisuals(toolCtx, rawArgs)
	case "get_catalog_stats":
		res, attrs = h.toolGetCatalogStats(toolCtx, rawArgs)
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
	if msg := decodeStrictArgs("search_titles", rawArgs, &args, false); msg != "" {
		return toolError(msg), nil
	}
	if containsNUL(args.TextQuery, args.VisualQuery, args.AudioQuery, args.ReleaseAfter, args.ReleaseBefore) {
		return toolError("string arguments must not contain NUL bytes"), nil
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
		logToolFailure("MCP search_titles failed", err)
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

type foundSimilarResponse struct {
	Found bool `json:"found"`
	*models.SimilarResult
}

func (h *Handler) toolFindSimilarTitles(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppIDOrTitle      any      `json:"appid_or_title"`
		Channels          []string `json:"channels"`
		IncludeValveGraph *bool    `json:"include_valve_graph"`
		Limit             *int     `json:"limit"`
	}
	if msg := decodeStrictArgs("find_similar_titles", rawArgs, &args, true); msg != "" {
		return toolError(msg), nil
	}
	seedQuery, err := validateAppIDOrTitle(args.AppIDOrTitle)
	if err != nil {
		return toolError(err.Error()), nil
	}
	var channels []string
	if args.Channels == nil {
		channels = []string{"text", "visual", "audio"}
	} else {
		if len(args.Channels) > 3 {
			return toolError("channels must contain at most 3 entries"), nil
		}
		seen := make(map[string]struct{}, len(args.Channels))
		channels = make([]string, 0, len(args.Channels))
		for _, ch := range args.Channels {
			if strings.ContainsRune(ch, 0) {
				return toolError("channels must not contain NUL bytes"), nil
			}
			switch ch {
			case "text", "visual", "audio":
				if _, ok := seen[ch]; !ok {
					seen[ch] = struct{}{}
					channels = append(channels, ch)
				}
			default:
				return toolError("channels entries must be one of: text, visual, audio"), nil
			}
		}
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
		logToolFailure("MCP find_similar_titles failed", err)
		return toolError("find_similar_titles failed"), nil
	}
	if res == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"query": seedQuery,
			"error": "Seed title not found in catalog.",
		}), []any{"found", false}
	}
	return jsonTextResult(foundSimilarResponse{Found: true, SimilarResult: res}), []any{
		"found", true,
		"seed_appid", res.SeedTitle.AppID,
		"channels", strings.Join(res.ActiveChannels, ","),
		"hits", len(res.Hits),
	}
}

type foundTitleDetailsResponse struct {
	Found bool `json:"found"`
	*models.TitleDetails
}

func (h *Handler) toolGetTitleDetails(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppID any `json:"appid"`
	}
	if msg := decodeStrictArgs("get_title_details", rawArgs, &args, true); msg != "" {
		return toolError(msg), nil
	}
	appid, err := validateAppID(args.AppID)
	if err != nil {
		return toolError(err.Error()), nil
	}

	details, err := h.deps.SearchEngine.GetTitleDetails(ctx, appid)
	if err != nil {
		logToolFailure("MCP get_title_details failed", err, "appid", appid)
		return toolError("get_title_details failed"), []any{"appid", appid}
	}
	if details == nil {
		return jsonTextResult(map[string]any{
			"found": false,
			"appid": appid,
			"error": "Title not found in catalog.",
		}), []any{"appid", appid, "found", false}
	}
	return jsonTextResult(foundTitleDetailsResponse{Found: true, TitleDetails: details}), []any{"appid", appid, "found", true}
}

func (h *Handler) toolInspectTitleVisuals(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct {
		AppID     any  `json:"appid"`
		MaxImages *int `json:"max_images"`
	}
	if msg := decodeStrictArgs("inspect_title_visuals", rawArgs, &args, true); msg != "" {
		return toolError(msg), nil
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
		logToolFailure("MCP inspect_title_visuals DB lookup failed", err, "appid", appid)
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

func (h *Handler) toolGetCatalogStats(ctx context.Context, rawArgs json.RawMessage) (callToolResult, []any) {
	var args struct{}
	if msg := decodeStrictArgs("get_catalog_stats", rawArgs, &args, false); msg != "" {
		return toolError(msg), nil
	}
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
		logToolFailure("MCP get_catalog_stats failed", err)
		return toolError("get_catalog_stats failed"), nil
	}
	return jsonTextResult(stats.ToPublic()), []any{"total_titles", stats.TotalTitles}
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
		if strings.ContainsRune(x, 0) {
			return "", errors.New("appid_or_title must not contain NUL bytes")
		}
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
	if len(cleaned) <= MaxQueryChars {
		return cleaned
	}
	count := 0
	for i := range cleaned {
		if count == MaxQueryChars {
			return cleaned[:i]
		}
		count++
	}
	return cleaned
}

func truncateLabel(s string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func containsNUL(vals ...string) bool {
	for _, s := range vals {
		if strings.ContainsRune(s, 0) {
			return true
		}
	}
	return false
}

func decodeStrictArgs(toolName string, rawArgs json.RawMessage, dst any, useNumber bool) string {
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	if useNumber {
		dec.UseNumber()
	}
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return fmt.Sprintf("invalid %s arguments: unknown field", toolName)
		}
		return fmt.Sprintf("invalid %s arguments: malformed JSON or invalid field type", toolName)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Sprintf("invalid %s arguments: trailing JSON content", toolName)
	}
	return ""
}

func logToolFailure(msg string, err error, attrs ...any) {
	args := make([]any, 0, 2+len(attrs))
	args = append(args, "err", err)
	args = append(args, attrs...)
	if errors.Is(err, context.Canceled) {
		slog.Debug(msg, args...)
		return
	}
	slog.Error(msg, args...)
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
		Content:           []contentBlock{{Type: "text", Text: string(b)}},
		StructuredContent: v,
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

func readBounded(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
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
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errTooLarge
		}
		return nil, errors.New("failed to read request body")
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

func writeRPCError(w http.ResponseWriter, method string, status, code int, message string) {
	body, _ := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      json.RawMessage("null"),
		Error:   &rpcError{Code: code, Message: message},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if method != http.MethodHead {
		_, _ = w.Write(body)
	}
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

var (
	canonicalTools        []ToolDescriptor
	cachedToolsListResult json.RawMessage
)

func readOnlyAnnotations(title string) *ToolAnnotations {
	return &ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   false,
	}
}

func init() {
	canonicalTools = []ToolDescriptor{
		{
			Name:        "search_titles",
			Title:       "Search Steam Titles",
			Cost:        CostForTool("search_titles"),
			Description: "Hybrid 3-channel (Text, Visual, Audio) + FTS + structured filter search across Steam Titles.",
			Annotations: readOnlyAnnotations("Search Steam Titles"),
			InputSchema: map[string]any{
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
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"total", "active_channels", "hits"},
				"properties": map[string]any{
					"total":           map[string]any{"type": "integer"},
					"active_channels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"warnings":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"hits":            map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				},
			},
		},
		{
			Name:        "find_similar_titles",
			Title:       "Find Similar Steam Titles",
			Cost:        CostForTool("find_similar_titles"),
			Description: "Find Steam Titles similar to a seed AppID or Title name across Search Channels and Valve's graph.",
			Annotations: readOnlyAnnotations("Find Similar Steam Titles"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"appid_or_title"},
				"properties": map[string]any{
					"appid_or_title": map[string]any{
						"description": "Integer Steam AppID or Title name string",
						"oneOf": []map[string]any{
							{"type": "integer", "minimum": 1},
							{"type": "string", "minLength": 1, "maxLength": MaxQueryChars},
						},
					},
					"channels":            map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"text", "visual", "audio"}}},
					"include_valve_graph": map[string]any{"type": "boolean"},
					"limit":               map[string]any{"type": "integer", "minimum": 1, "maximum": search.MaxSearchLimit},
				},
			},
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"found"},
				"properties": map[string]any{
					"found":           map[string]any{"type": "boolean"},
					"seed_title":      map[string]any{"type": "object"},
					"active_channels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"warnings":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"hits":            map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"error":           map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "get_title_details",
			Title:       "Get Steam Title Details",
			Cost:        CostForTool("get_title_details"),
			Description: "Retrieve full Signals for a Steam Title: metadata, tags, EN/KO/negative reviews, achievements, patch notes.",
			Annotations: readOnlyAnnotations("Get Steam Title Details"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"appid"},
				"properties": map[string]any{
					"appid": map[string]any{"type": "integer", "minimum": 1},
				},
			},
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"found"},
				"properties": map[string]any{
					"found":        map[string]any{"type": "boolean"},
					"appid":        map[string]any{"type": "integer"},
					"name":         map[string]any{"type": "string"},
					"reviews":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"patch_notes":  map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"achievements": map[string]any{"type": "object"},
					"error":        map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "inspect_title_visuals",
			Title:       "Inspect Steam Title Visuals",
			Cost:        CostForTool("inspect_title_visuals"),
			Description: "Return verified Steam CDN screenshot/GIF/header URLs and the Steam store link for a title. If your client environment can fetch/view image URLs directly, open them to inspect art style and UI.",
			Annotations: readOnlyAnnotations("Inspect Steam Title Visuals"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"appid"},
				"properties": map[string]any{
					"appid":      map[string]any{"type": "integer", "minimum": 1},
					"max_images": map[string]any{"type": "integer", "minimum": 1, "maximum": MaxVisualImages},
				},
			},
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"appid", "found", "store_url", "images_returned", "images"},
				"properties": map[string]any{
					"appid":           map[string]any{"type": "integer"},
					"found":           map[string]any{"type": "boolean"},
					"store_url":       map[string]any{"type": "string"},
					"images_returned": map[string]any{"type": "integer"},
					"images":          map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"message":         map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "get_catalog_stats",
			Title:       "Get Steam Catalog Stats",
			Cost:        CostForTool("get_catalog_stats"),
			Description: "Return Steam catalog coverage across Signals, Search Channels, and worker telemetry.",
			Annotations: readOnlyAnnotations("Get Steam Catalog Stats"),
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"total_titles"},
				"properties": map[string]any{
					"total_titles":           map[string]any{"type": "integer"},
					"text_embedded":          map[string]any{"type": "integer"},
					"visual_embedded_titles": map[string]any{"type": "integer"},
					"visual_embedded_frames": map[string]any{"type": "integer"},
					"audio_embedded":         map[string]any{"type": "integer"},
					"reviews_count":          map[string]any{"type": "integer"},
					"tags_count":             map[string]any{"type": "integer"},
				},
			},
		},
	}

	raw, err := json.Marshal(map[string]any{"tools": canonicalTools})
	if err != nil {
		panic("failed to pre-marshal MCP tool definitions: " + err.Error())
	}
	cachedToolsListResult = json.RawMessage(raw)
}

// ToolDescriptors returns the canonical ordered list of published MCP tools.
func ToolDescriptors() []ToolDescriptor {
	out := make([]ToolDescriptor, len(canonicalTools))
	copy(out, canonicalTools)
	return out
}
