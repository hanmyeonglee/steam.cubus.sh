package admin

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

const (
	AppVersion        = "0.1.0"
	MinAdminTokenLen  = 16
	MaxAdminBodyBytes = 16 << 10 // 16 KiB
)

// SettingsSchema describes the admin.cubus.sh settings UI contract (flat JSON, no embedder_device).
var SettingsSchema = []map[string]any{
	{
		"key":   "crawler_enabled",
		"label": "Crawler enabled",
		"type":  "bool",
		"help":  "Enable or pause the background Steam catalog harvester.",
	},
	{
		"key":   "storefront_delay_ms",
		"label": "Storefront delay (ms)",
		"type":  "int",
		"min":   config.MinStorefrontDelayMS,
		"max":   config.MaxStorefrontDelayMS,
		"help":  "Minimum delay between Steam Storefront HTTP requests in milliseconds (500–60,000).",
	},
	{
		"key":   "embedder_enabled",
		"label": "Embedder enabled",
		"type":  "bool",
		"help":  "Enable or pause the background 3-channel multimodal embedder worker (delegated to gpu-worker).",
	},
}

// Config holds validated configuration for the internal Admin API (:9090).
// Disabled strictly when BindCIDR is invalid/unset.
type Config struct {
	Enabled    bool
	BindCIDR   netip.Prefix
	AllowCIDR  netip.Prefix
	Token      string
	Port       int
	PublicPort int
}

// String redacts Token.
func (c Config) String() string {
	tok := "<unset>"
	if c.Token != "" {
		tok = "[redacted]"
	}
	return fmt.Sprintf("AdminConfig{Enabled=%v Port=%d BindCIDR=%s AllowCIDR=%s Token=%s}",
		c.Enabled, c.Port, c.BindCIDR, c.AllowCIDR, tok)
}

func parseCIDR(raw, name string) (netip.Prefix, bool, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return netip.Prefix{}, false, nil
	}
	if !strings.Contains(v, "/") {
		return netip.Prefix{}, false, fmt.Errorf("invalid %s %q: expected CIDR notation (e.g. 172.31.0.0/24)", name, raw)
	}
	prefix, err := netip.ParsePrefix(v)
	if err != nil {
		return netip.Prefix{}, false, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if prefix.Bits() == 0 {
		return netip.Prefix{}, false, fmt.Errorf("%s %q must not be a catch-all /0 prefix", name, raw)
	}
	addr := prefix.Addr()
	if addr.IsUnspecified() {
		return netip.Prefix{}, false, fmt.Errorf("%s %q must not use an unspecified network address", name, raw)
	}
	if addr.Is4In6() {
		return netip.Prefix{}, false, fmt.Errorf("%s %q must not use an IPv4-mapped IPv6 prefix", name, raw)
	}
	return prefix.Masked(), true, nil
}

func isPlaceholder(v string) bool {
	low := strings.ToLower(strings.TrimSpace(v))
	return strings.HasPrefix(low, "replace-with-") || low == "changeme" || low == "change-me"
}

func validateAdminToken(raw string) (string, error) {
	tok := strings.TrimSpace(raw)
	if tok == "" {
		return "", nil
	}
	if isPlaceholder(tok) {
		return "", errors.New("ADMIN_API_TOKEN must not be a placeholder")
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] <= 0x20 || tok[i] >= 0x7F {
			return "", errors.New("ADMIN_API_TOKEN must contain printable non-whitespace ASCII characters only")
		}
	}
	if len(tok) < MinAdminTokenLen {
		return "", fmt.Errorf("ADMIN_API_TOKEN must be at least %d bytes", MinAdminTokenLen)
	}
	return tok, nil
}

// LoadConfig validates internal Admin API settings from config.Config.
func LoadConfig(cfg config.Config) (Config, error) {
	if cfg.AdminPort < 1 || cfg.AdminPort > 65535 {
		return Config{}, fmt.Errorf("invalid ADMIN_PORT %d", cfg.AdminPort)
	}
	if cfg.AdminPort == cfg.PublicPort {
		return Config{}, fmt.Errorf("ADMIN_PORT (%d) must differ from PUBLIC_PORT (%d)", cfg.AdminPort, cfg.PublicPort)
	}

	bindCIDR, hasBind, err := parseCIDR(cfg.AdminBindCIDR, "ADMIN_BIND_CIDR")
	if err != nil {
		return Config{}, err
	}
	allowCIDR, hasAllow, err := parseCIDR(cfg.AdminAllowCIDR, "ADMIN_ALLOW_CIDR")
	if err != nil {
		return Config{}, err
	}
	token, err := validateAdminToken(cfg.AdminAPIToken)
	if err != nil {
		return Config{}, err
	}

	if hasBind {
		if !hasAllow {
			return Config{}, errors.New("ADMIN_ALLOW_CIDR is required when ADMIN_BIND_CIDR is set")
		}
		if token == "" && !allowCIDR.IsSingleIP() {
			return Config{}, errors.New("ADMIN_API_TOKEN is required unless ADMIN_ALLOW_CIDR is restricted to a single host (/32 or /128)")
		}
	}

	return Config{
		Enabled:    hasBind,
		BindCIDR:   bindCIDR,
		AllowCIDR:  allowCIDR,
		Token:      token,
		Port:       cfg.AdminPort,
		PublicPort: cfg.PublicPort,
	}, nil
}

// ListInterfaceIPs enumerates assigned local non-unspecified interface IPs.
func ListInterfaceIPs() ([]netip.Addr, error) {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ifAddrs))
	for _, a := range ifAddrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if addr.IsUnspecified() || (addr.Is6() && addr.IsLinkLocalUnicast()) {
			continue
		}
		out = append(out, addr)
	}
	return out, nil
}

// ResolveBindAddr selects a local interface IP strictly inside ADMIN_BIND_CIDR (never 0.0.0.0 or ::).
func ResolveBindAddr(cfg Config, interfaceIPs []netip.Addr) (string, error) {
	if !cfg.Enabled {
		return "", errors.New("ADMIN_BIND_CIDR is required to bind the internal Admin API")
	}
	if cfg.Port < 1 || cfg.Port > 65535 || cfg.Port == cfg.PublicPort {
		return "", fmt.Errorf("invalid admin port %d", cfg.Port)
	}
	addrs := interfaceIPs
	if addrs == nil {
		var err error
		addrs, err = ListInterfaceIPs()
		if err != nil {
			return "", fmt.Errorf("enumerate local interface IPs: %w", err)
		}
	}
	for _, raw := range addrs {
		addr := raw.Unmap()
		if !addr.IsValid() || addr.IsUnspecified() {
			continue
		}
		if cfg.BindCIDR.Contains(addr) {
			return net.JoinHostPort(addr.String(), strconv.Itoa(cfg.Port)), nil
		}
	}
	return "", fmt.Errorf("no local interface IP found inside ADMIN_BIND_CIDR %s", cfg.BindCIDR)
}

// SettingsStore abstracts runtime_settings persistence for the Admin API.
type SettingsStore interface {
	GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error)
	UpdateRuntimeSettings(ctx context.Context, patch db.RuntimeSettingsPatch) (models.RuntimeSettings, error)
}

// UserStore abstracts user management persistence for the Admin API.
type UserStore interface {
	ListUsers(ctx context.Context, statusFilter string) ([]models.User, error)
	ApproveUser(ctx context.Context, id string) (models.User, error)
	DenyUser(ctx context.Context, id string) (models.User, error)
}

// HandlerDeps wires dependencies into the internal Admin API HTTP handler.
type HandlerDeps struct {
	Config                   Config
	SettingsStore            SettingsStore
	UserStore                UserStore
	SearchEngine             search.Engine
	GetCrawlerStatus         func() models.CrawlerStatus
	GetEmbedderStatus        func() models.EmbedderStatus
	OnStorefrontDelayUpdated func(delayMS int)
	DisableUsers             bool
}

// NewHandler builds the internal Admin API HTTP handler with strict TCP peer CIDR
// enforcement (never trusting X-Forwarded-For), optional constant-time Bearer token auth,
// optional user approval/revocation endpoints, and flat secret-free settings endpoints.
func NewHandler(deps HandlerDeps) (http.Handler, error) {
	if !deps.Config.Enabled {
		return nil, errors.New("admin API cannot be created without a validated ADMIN_BIND_CIDR")
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /admin/v1/manifest", func(w http.ResponseWriter, r *http.Request) {
		endpoints := map[string]string{
			"settings_get":    "GET /admin/v1/settings",
			"settings_update": "PATCH /admin/v1/settings",
			"stats":           "GET /admin/v1/stats",
		}
		manifest := map[string]any{
			"service":         "steam",
			"version":         AppVersion,
			"endpoints":       endpoints,
			"settings_schema": SettingsSchema,
		}
		if deps.DisableUsers {
			manifest["capabilities"] = []string{"settings", "stats"}
		} else {
			manifest["capabilities"] = []string{"users", "settings", "stats"}
			manifest["user_capabilities"] = map[string]bool{
				"approve": true,
				"deny":    true,
			}
			manifest["user_columns"] = []any{}
			endpoints["users_list"] = "GET /admin/v1/users"
			endpoints["user_approve"] = "POST /admin/v1/users/{id}/approve"
			endpoints["user_deny"] = "POST /admin/v1/users/{id}/deny"
		}
		writeJSON(w, http.StatusOK, manifest)
	})

	if !deps.DisableUsers {
		mux.HandleFunc("GET /admin/v1/users", func(w http.ResponseWriter, r *http.Request) {
			if deps.UserStore == nil {
				writeAdminError(w, http.StatusServiceUnavailable, "user store not configured")
				return
			}
			statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
			if statusFilter != "" &&
				statusFilter != models.UserStatusPending &&
				statusFilter != models.UserStatusActive &&
				statusFilter != models.UserStatusDenied {
				writeAdminError(w, http.StatusBadRequest, "invalid status filter (expected pending, active, or denied)")
				return
			}
			users, err := deps.UserStore.ListUsers(r.Context(), statusFilter)
			if err != nil {
				slog.Error("admin GET /admin/v1/users failed", "err", err)
				writeAdminError(w, http.StatusInternalServerError, "failed to list users")
				return
			}
			if users == nil {
				users = []models.User{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"users": users})
		})

		mux.HandleFunc("POST /admin/v1/users/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
			if deps.UserStore == nil {
				writeAdminError(w, http.StatusServiceUnavailable, "user store not configured")
				return
			}
			id := strings.TrimSpace(r.PathValue("id"))
			u, err := deps.UserStore.ApproveUser(r.Context(), id)
			if errors.Is(err, models.ErrNotFound) {
				writeAdminError(w, http.StatusNotFound, "user not found")
				return
			}
			if err != nil {
				slog.Error("admin POST /admin/v1/users/{id}/approve failed", "id", id, "err", err)
				writeAdminError(w, http.StatusInternalServerError, "failed to approve user")
				return
			}
			writeJSON(w, http.StatusOK, u)
		})

		mux.HandleFunc("POST /admin/v1/users/{id}/deny", func(w http.ResponseWriter, r *http.Request) {
			if deps.UserStore == nil {
				writeAdminError(w, http.StatusServiceUnavailable, "user store not configured")
				return
			}
			id := strings.TrimSpace(r.PathValue("id"))
			u, err := deps.UserStore.DenyUser(r.Context(), id)
			if errors.Is(err, models.ErrNotFound) {
				writeAdminError(w, http.StatusNotFound, "user not found")
				return
			}
			if err != nil {
				slog.Error("admin POST /admin/v1/users/{id}/deny failed", "id", id, "err", err)
				writeAdminError(w, http.StatusInternalServerError, "failed to deny user")
				return
			}
			writeJSON(w, http.StatusOK, u)
		})
	}

	mux.HandleFunc("GET /admin/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		rt, err := deps.SettingsStore.GetRuntimeSettings(r.Context())
		if err != nil {
			slog.Error("admin GET /admin/v1/settings failed", "err", err)
			writeAdminError(w, http.StatusInternalServerError, "internal server error")
			return
		}
		writeJSON(w, http.StatusOK, serializeFlatSettings(rt))
	})

	mux.HandleFunc("PATCH /admin/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		raw, status, errMsg := readBoundedBody(r, MaxAdminBodyBytes)
		if errMsg != "" {
			writeAdminError(w, status, errMsg)
			return
		}
		patch, status, errMsg := parseAndValidateSettingsPatch(raw)
		if errMsg != "" {
			writeAdminError(w, status, errMsg)
			return
		}
		updated, err := deps.SettingsStore.UpdateRuntimeSettings(r.Context(), patch)
		if err != nil {
			slog.Error("admin PATCH /admin/v1/settings failed", "err", err)
			writeAdminError(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if patch.StorefrontDelayMS != nil && deps.OnStorefrontDelayUpdated != nil {
			deps.OnStorefrontDelayUpdated(updated.StorefrontDelayMS)
		}
		writeJSON(w, http.StatusOK, serializeFlatSettings(updated))
	})

	mux.HandleFunc("GET /admin/v1/stats", func(w http.ResponseWriter, r *http.Request) {
		if deps.SearchEngine == nil {
			writeAdminError(w, http.StatusServiceUnavailable, "search engine not configured")
			return
		}
		cs := models.CrawlerStatus{Phase: "idle"}
		if deps.GetCrawlerStatus != nil {
			cs = deps.GetCrawlerStatus()
		}
		es := models.EmbedderStatus{}
		if deps.GetEmbedderStatus != nil {
			es = deps.GetEmbedderStatus()
		}
		stats, err := deps.SearchEngine.GetCatalogStats(r.Context(), cs, es)
		if err != nil {
			slog.Error("admin GET /admin/v1/stats failed", "err", err)
			writeAdminError(w, http.StatusInternalServerError, "internal server error")
			return
		}
		writeJSON(w, http.StatusOK, buildAdminStatsResponse(stats))
	})

	return adminGuardMiddleware(mux, deps.Config), nil
}

func adminGuardMiddleware(next http.Handler, cfg Config) http.Handler {
	tokenBytes := []byte(cfg.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		// Strictly parse TCP peer IP from RemoteAddr — NEVER trust X-Forwarded-For or X-Real-IP.
		peerIP, ok := parsePeerIP(r.RemoteAddr)
		if !ok {
			writeAdminError(w, http.StatusForbidden, "invalid peer address")
			return
		}
		if !cfg.AllowCIDR.Contains(peerIP) {
			writeAdminError(w, http.StatusForbidden, "peer outside allowed admin subnet")
			return
		}

		if len(tokenBytes) > 0 {
			authHeaders := r.Header.Values("Authorization")
			if len(authHeaders) != 1 || !matchBearer(authHeaders[0], tokenBytes) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="steam-admin"`)
				writeAdminError(w, http.StatusUnauthorized, "missing or invalid admin bearer token")
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func parsePeerIP(remoteAddr string) (netip.Addr, bool) {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" || strings.Contains(host, "%") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func matchBearer(header string, expected []byte) bool {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return false
	}
	got := []byte(parts[1])
	return len(got) == len(expected) && subtle.ConstantTimeCompare(got, expected) == 1
}

func serializeFlatSettings(rt models.RuntimeSettings) map[string]any {
	return map[string]any{
		"crawler_enabled":     rt.CrawlerEnabled,
		"storefront_delay_ms": rt.StorefrontDelayMS,
		"embedder_enabled":    rt.EmbedderEnabled,
	}
}

// StatsProgressItem represents one standardized progress bar entry for GET /admin/v1/stats.
type StatsProgressItem struct {
	Label   string `json:"label"`
	Current int    `json:"current"`
	Total   int    `json:"total"`
	Detail  string `json:"detail"`
}

// StatsMetricItem represents one standardized metric card entry for GET /admin/v1/stats.
type StatsMetricItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// AdminStatsResponse preserves all existing models.CatalogStats top-level fields while
// appending the standardized summary, progress, and metrics fields for admin.cubus.sh.
type AdminStatsResponse struct {
	models.CatalogStats
	Summary  string              `json:"summary"`
	Progress []StatsProgressItem `json:"progress"`
	Metrics  []StatsMetricItem   `json:"metrics"`
}

func formatCrawlerState(st models.CatalogStats) string {
	if !st.Crawler.Running {
		return "stopped"
	}
	phase := strings.TrimSpace(st.Crawler.Phase)
	if phase == "paused" || phase == "idle" {
		return phase
	}
	if phase == "" {
		if !st.RuntimeSettings.CrawlerEnabled {
			return "paused"
		}
		return "running"
	}
	return fmt.Sprintf("running (%s)", phase)
}

func formatEmbedderState(st models.CatalogStats) string {
	if !st.Embedder.Running {
		return "stopped"
	}
	if st.Embedder.ActiveChannel != nil {
		if ch := strings.TrimSpace(*st.Embedder.ActiveChannel); ch != "" {
			return fmt.Sprintf("running (%s)", ch)
		}
	}
	if !st.RuntimeSettings.EmbedderEnabled {
		return "paused"
	}
	return "idle"
}

func buildAdminStatsResponse(st models.CatalogStats) AdminStatsResponse {
	total := max(0, st.TotalTitles)
	crawlerState := formatCrawlerState(st)
	embedderState := formatEmbedderState(st)

	gpuWorkerState := strings.TrimSpace(st.Embedder.GPUWorkerStatus)
	if gpuWorkerState == "" {
		gpuWorkerState = "unknown"
	}

	phase := strings.TrimSpace(st.Crawler.Phase)
	if phase == "" {
		phase = "idle"
	}
	basicDetail := fmt.Sprintf("phase: %s", phase)
	if st.Crawler.CurrentAppID != nil && *st.Crawler.CurrentAppID > 0 {
		basicDetail = fmt.Sprintf("phase: %s · appid %d", phase, *st.Crawler.CurrentAppID)
	}

	last429 := "none"
	if st.Last429At != nil && !st.Last429At.IsZero() {
		last429 = st.Last429At.UTC().Format(time.RFC3339)
	}

	summary := fmt.Sprintf("%d titles · crawler: %s · embedder: %s", total, crawlerState, embedderState)

	progress := []StatsProgressItem{
		{
			Label:   "Basic Sync (Tags & Summary)",
			Current: max(0, st.BasicSynced),
			Total:   total,
			Detail:  basicDetail,
		},
		{
			Label:   "Details (EN/KO & GIFs)",
			Current: max(0, st.DetailsSynced),
			Total:   total,
			Detail:  "",
		},
		{
			Label:   "Reviews & Playtime",
			Current: max(0, st.ReviewsSynced),
			Total:   total,
			Detail:  "",
		},
		{
			Label:   "Extras (Similar / Achievements / Deck)",
			Current: max(0, st.ExtrasSynced),
			Total:   total,
			Detail:  "",
		},
		{
			Label:   "Text Embedding (bge-m3)",
			Current: max(0, st.TextEmbedded),
			Total:   total,
			Detail:  "",
		},
		{
			Label:   "Visual Embedding (SigLIP 2)",
			Current: max(0, st.VisualEmbeddedTitles),
			Total:   total,
			Detail:  fmt.Sprintf("%d frames", max(0, st.VisualEmbeddedFrames)),
		},
		{
			Label:   "Audio Embedding (CLAP)",
			Current: max(0, st.AudioEmbedded),
			Total:   total,
			Detail:  "",
		},
	}

	metrics := []StatsMetricItem{
		{Label: "Crawler", Value: crawlerState},
		{Label: "Embedder", Value: embedderState},
		{Label: "GPU Worker", Value: gpuWorkerState},
		{Label: "Tags", Value: strconv.Itoa(max(0, st.TagsCount))},
		{Label: "Reviews Collected", Value: strconv.Itoa(max(0, st.ReviewsCount))},
		{Label: "Error Titles", Value: strconv.Itoa(max(0, st.ErrorTitles))},
		{Label: "429 Backoffs", Value: strconv.Itoa(max(0, st.Total429Count))},
		{Label: "Last 429", Value: last429},
	}

	return AdminStatsResponse{
		CatalogStats: st,
		Summary:      summary,
		Progress:     progress,
		Metrics:      metrics,
	}
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, int, string) {
	if clVals := r.Header.Values("Content-Length"); len(clVals) > 1 {
		return nil, http.StatusBadRequest, "invalid Content-Length header"
	} else if len(clVals) == 1 {
		clStr := strings.TrimSpace(clVals[0])
		n, err := strconv.ParseInt(clStr, 10, 64)
		if err != nil || n < 0 {
			return nil, http.StatusBadRequest, "invalid Content-Length header"
		}
		if n > maxBytes {
			return nil, http.StatusRequestEntityTooLarge, "request body too large"
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "failed to read request body"
	}
	if int64(len(raw)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, "request body too large"
	}
	return raw, 0, ""
}

// parseAndValidateSettingsPatch enforces strict JSON object parsing (no duplicate keys,
// no trailing tokens, no unknown keys, exact types and ranges).
func parseAndValidateSettingsPatch(raw []byte) (db.RuntimeSettingsPatch, int, string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "settings patch must be a JSON object"
	}

	seen := make(map[string]struct{})
	var patch db.RuntimeSettingsPatch
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
		}
		key, ok := keyTok.(string)
		if !ok {
			return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
		}
		if _, dup := seen[key]; dup {
			return db.RuntimeSettingsPatch{}, http.StatusBadRequest, fmt.Sprintf("duplicate JSON key %q", key)
		}
		seen[key] = struct{}{}

		var val any
		if err := dec.Decode(&val); err != nil {
			return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
		}

		switch key {
		case "crawler_enabled":
			b, ok := val.(bool)
			if !ok {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "crawler_enabled must be a boolean"
			}
			patch.CrawlerEnabled = &b
		case "embedder_enabled":
			b, ok := val.(bool)
			if !ok {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "embedder_enabled must be a boolean"
			}
			patch.EmbedderEnabled = &b
		case "storefront_delay_ms":
			num, ok := val.(json.Number)
			if !ok {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "storefront_delay_ms must be an integer"
			}
			s := num.String()
			if strings.ContainsAny(s, ".eE") {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "storefront_delay_ms must be an integer"
			}
			iv, err := strconv.Atoi(s)
			if err != nil {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "storefront_delay_ms must be an integer"
			}
			if iv < config.MinStorefrontDelayMS || iv > config.MaxStorefrontDelayMS {
				return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, fmt.Sprintf(
					"storefront_delay_ms must be between %d and %d",
					config.MinStorefrontDelayMS, config.MaxStorefrontDelayMS,
				)
			}
			patch.StorefrontDelayMS = &iv
		default:
			return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, fmt.Sprintf("unknown field %q", key)
		}
	}

	// Consume closing '}' and ensure no trailing tokens.
	if endTok, err := dec.Token(); err != nil || endTok != json.Delim('}') {
		return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
	}
	if _, err := dec.Token(); err != io.EOF {
		return db.RuntimeSettingsPatch{}, http.StatusBadRequest, "invalid settings patch JSON"
	}
	if len(seen) == 0 {
		return db.RuntimeSettingsPatch{}, http.StatusUnprocessableEntity, "settings patch must contain at least one field"
	}
	return patch, 0, ""
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeAdminError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
