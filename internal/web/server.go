package web

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

//go:embed static/* templates/*.html
var staticFS embed.FS

const (
	MaxSearchBodyBytes  int64 = 32 << 10 // 32 KiB
	MaxQueryChars             = 500
	MaxRateLimitEntries       = 10_000
)

// PublicCSP matches the strict Content-Security-Policy for steam.cubus.sh.
const PublicCSP = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' " +
	"https://shared.fastly.steamstatic.com " +
	"https://shared.akamai.steamstatic.com " +
	"https://clan.fastly.steamstatic.com " +
	"https://cdn.akamai.steamstatic.com " +
	"https://cdn.cloudflare.steamstatic.com " +
	"https://steamcdn-a.akamaihd.net " +
	"https://steamstore-a.akamaihd.net " +
	"https://steamuserimages-a.akamaihd.net " +
	"https://media.st.dl.eccdnx.com " +
	"data:; " +
	"connect-src 'self'; " +
	"font-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"frame-ancestors 'none'; " +
	"form-action 'self'"

var trustedProxyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

func isTrustedProxyIP(addr netip.Addr) bool {
	u := addr.Unmap()
	for _, p := range trustedProxyPrefixes {
		if p.Contains(u) {
			return true
		}
	}
	return false
}

func parseIP(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	if s == "" || strings.Contains(s, "%") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// ExtractClientIP resolves real client IP while defeating proxy-header and leftmost XFF spoofing.
func ExtractClientIP(r *http.Request, trustProxyHeaders bool) string {
	peerIP, ok := parseIP(r.RemoteAddr)
	if trustProxyHeaders && ok && isTrustedProxyIP(peerIP) {
		xRealIPs := r.Header.Values("X-Real-IP")
		if len(xRealIPs) == 1 {
			if addr, ok := parseIP(xRealIPs[0]); ok {
				return addr.String()
			}
		}
		xffs := r.Header.Values("X-Forwarded-For")
		if len(xffs) > 0 {
			combined := strings.Join(xffs, ",")
			parts := strings.Split(combined, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if addr, ok := parseIP(parts[i]); ok {
					return addr.String()
				}
			}
		}
	}
	if ok {
		return peerIP.String()
	}
	return "unknown"
}

type bucketEntry struct {
	key    string
	tokens float64
	lastTS time.Time
}

// BoundedIPRateLimiter is a thread-safe LRU-bounded per-IP token bucket limiter.
type BoundedIPRateLimiter struct {
	mu           sync.Mutex
	capacity     float64
	window       time.Duration
	refillPerSec float64
	maxEntries   int
	nowFn        func() time.Time
	items        map[string]*list.Element
	order        *list.List // front = oldest, back = most recently used
}

func NewBoundedIPRateLimiter(capacity int, window time.Duration, maxEntries int, nowFn func() time.Time) *BoundedIPRateLimiter {
	if capacity < 1 {
		capacity = 30
	}
	if window <= 0 {
		window = time.Minute
	}
	if maxEntries < 1 {
		maxEntries = MaxRateLimitEntries
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &BoundedIPRateLimiter{
		capacity:     float64(capacity),
		window:       window,
		refillPerSec: float64(capacity) / window.Seconds(),
		maxEntries:   maxEntries,
		nowFn:        nowFn,
		items:        make(map[string]*list.Element),
		order:        list.New(),
	}
}

func (l *BoundedIPRateLimiter) Size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.items)
}

func (l *BoundedIPRateLimiter) evictIfFull(now time.Time) {
	if len(l.items) < l.maxEntries {
		return
	}
	inspected := 0
	for el := l.order.Front(); el != nil && inspected < 64; {
		next := el.Next()
		ent := el.Value.(*bucketEntry)
		inspected++
		if now.Sub(ent.lastTS) >= l.window {
			l.order.Remove(el)
			delete(l.items, ent.key)
		}
		el = next
	}
	for len(l.items) >= l.maxEntries {
		front := l.order.Front()
		if front == nil {
			break
		}
		ent := front.Value.(*bucketEntry)
		l.order.Remove(front)
		delete(l.items, ent.key)
	}
}

// Allow checks and consumes 1 token for key, returning (allowed, retryAfterSeconds).
func (l *BoundedIPRateLimiter) Allow(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFn()
	if el, ok := l.items[key]; ok {
		ent := el.Value.(*bucketEntry)
		elapsed := now.Sub(ent.lastTS).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		ent.tokens = math.Min(l.capacity, ent.tokens+elapsed*l.refillPerSec)
		ent.lastTS = now
		l.order.MoveToBack(el)

		if ent.tokens >= 1.0 {
			ent.tokens -= 1.0
			return true, 0
		}
		deficit := 1.0 - ent.tokens
		retryAfter := max(1, int(math.Ceil(deficit/l.refillPerSec)))
		return false, retryAfter
	}

	l.evictIfFull(now)
	ent := &bucketEntry{
		key:    key,
		tokens: l.capacity - 1.0,
		lastTS: now,
	}
	el := l.order.PushBack(ent)
	l.items[key] = el
	return true, 0
}

// DBPinger checks PostgreSQL health for /healthz.
type DBPinger interface {
	Ping(ctx context.Context) bool
}

// Deps wires dependencies for the public HTTP server (:8000).
type Deps struct {
	DB                DBPinger
	SearchEngine      search.Engine
	MCPHandler        http.Handler
	AuthStore         auth.Store
	OAuthServer       *auth.OAuthServer
	SessionManager    *auth.SessionManager
	PasswordHasher    *auth.PasswordHasher
	PublicBaseURL     string
	GetCrawlerStatus  func() models.CrawlerStatus
	GetEmbedderStatus func() models.EmbedderStatus
	SearchLimiter     *BoundedIPRateLimiter
	ReadLimiter       *BoundedIPRateLimiter
	MCPLimiter        *BoundedIPRateLimiter
	TrustProxyHeaders bool
}

type searchRequestBody struct {
	TextQuery   *string              `json:"text_query"`
	VisualQuery *string              `json:"visual_query"`
	AudioQuery  *string              `json:"audio_query"`
	Filters     models.SearchFilters `json:"filters"`
	Limit       *int                 `json:"limit"`
	Offset      *int                 `json:"offset"`
}

// NewHandler constructs the public HTTP handler with embedded strict-CSP static UI,
// REST API, bounded IP rate limiters, and direct /mcp dispatch (no 307 redirect).
func NewHandler(deps Deps) http.Handler {
	searchLimiter := deps.SearchLimiter
	if searchLimiter == nil {
		searchLimiter = NewBoundedIPRateLimiter(30, time.Minute, MaxRateLimitEntries, nil)
	}
	readLimiter := deps.ReadLimiter
	if readLimiter == nil {
		readLimiter = NewBoundedIPRateLimiter(120, time.Minute, MaxRateLimitEntries, nil)
	}
	mcpLimiter := deps.MCPLimiter
	if mcpLimiter == nil {
		mcpLimiter = NewBoundedIPRateLimiter(60, time.Minute, MaxRateLimitEntries, nil)
	}

	enforceLimit := func(w http.ResponseWriter, r *http.Request, lim *BoundedIPRateLimiter) bool {
		ip := ExtractClientIP(r, deps.TrustProxyHeaders)
		allowed, retryAfter := lim.Allow(ip)
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"detail": "Rate limit exceeded. Please retry later."})
			return false
		}
		return true
	}

	mux := http.NewServeMux()

	// Embedded static UI with content-hash cache busting so Cloudflare/browser caches
	// never serve stale app.js/styles.css against a newly deployed index.html.
	subStatic, _ := fs.Sub(staticFS, "static")
	assetVersion := func(name string) string {
		b, err := fs.ReadFile(subStatic, name)
		if err != nil || len(b) == 0 {
			return "0"
		}
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:6])
	}
	cssVer := assetVersion("styles.css")
	jsVer := assetVersion("app.js")
	indexHTML, _ := fs.ReadFile(subStatic, "index.html")
	if len(indexHTML) > 0 {
		indexHTML = bytes.ReplaceAll(indexHTML, []byte(`href="/static/styles.css"`), []byte(`href="/static/styles.css?v=`+cssVer+`"`))
		indexHTML = bytes.ReplaceAll(indexHTML, []byte(`src="/static/app.js"`), []byte(`src="/static/app.js?v=`+jsVer+`"`))
	}
	fileSrv := http.StripPrefix("/static/", http.FileServer(http.FS(subStatic)))

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if len(indexHTML) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Web UI not found."})
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileSrv.ServeHTTP(w, r)
	})

	// Healthcheck (exempt direct loopback Docker healthchecks from rate limiting).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		peerIP, ok := parseIP(r.RemoteAddr)
		isDirectLoopback := ok && peerIP.IsLoopback() &&
			len(r.Header.Values("X-Real-IP")) == 0 &&
			len(r.Header.Values("X-Forwarded-For")) == 0
		if !isDirectLoopback {
			if !enforceLimit(w, r, readLimiter) {
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		if deps.DB != nil && deps.DB.Ping(r.Context()) {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
	})

	// POST /api/v1/search
	mux.HandleFunc("POST /api/v1/search", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, searchLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")

		raw, status, errMsg := readBoundedBody(r, MaxSearchBodyBytes)
		if errMsg != "" {
			writeJSON(w, status, map[string]string{"detail": errMsg})
			return
		}

		var body searchRequestBody
		if len(bytes.TrimSpace(raw)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "Invalid JSON request body."})
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "Invalid JSON request body."})
				return
			}
		}

		tq := derefString(body.TextQuery)
		vq := derefString(body.VisualQuery)
		aq := derefString(body.AudioQuery)
		if len([]rune(tq)) > MaxQueryChars || len([]rune(vq)) > MaxQueryChars || len([]rune(aq)) > MaxQueryChars {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "Query length exceeds 500 characters."})
			return
		}
		if err := body.Filters.NormalizeAndValidate(); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": err.Error()})
			return
		}
		limit := 20
		if body.Limit != nil {
			if *body.Limit < 1 || *body.Limit > search.MaxSearchLimit {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "limit out of range"})
				return
			}
			limit = *body.Limit
		}
		offset := 0
		if body.Offset != nil {
			if *body.Offset < 0 || *body.Offset > search.MaxSearchOffset {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "offset out of range"})
				return
			}
			offset = *body.Offset
		}

		res, err := deps.SearchEngine.SearchTitles(r.Context(), search.SearchParams{
			TextQuery:   tq,
			VisualQuery: vq,
			AudioQuery:  aq,
			Filters:     &body.Filters,
			Limit:       limit,
			Offset:      offset,
		})
		if err != nil {
			slog.Error("POST /api/v1/search failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// GET /api/v1/search
	mux.HandleFunc("GET /api/v1/search", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, searchLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		q := r.URL.Query()

		tq := q.Get("text_query")
		if tq == "" {
			tq = q.Get("q")
		}
		vq := q.Get("visual_query")
		aq := q.Get("audio_query")
		if len([]rune(tq)) > MaxQueryChars || len([]rune(vq)) > MaxQueryChars || len([]rune(aq)) > MaxQueryChars {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "Query length exceeds 500 characters."})
			return
		}

		filters, limit, offset, err := parseSearchQueryParams(q)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": err.Error()})
			return
		}
		res, err := deps.SearchEngine.SearchTitles(r.Context(), search.SearchParams{
			TextQuery:   tq,
			VisualQuery: vq,
			AudioQuery:  aq,
			Filters:     filters,
			Limit:       limit,
			Offset:      offset,
		})
		if err != nil {
			slog.Error("GET /api/v1/search failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// GET /api/v1/titles/{appid}
	mux.HandleFunc("GET /api/v1/titles/{appid}", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, readLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		appid, err := parsePathAppID(r.PathValue("appid"))
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": err.Error()})
			return
		}
		details, err := deps.SearchEngine.GetTitleDetails(r.Context(), appid)
		if err != nil {
			slog.Error("GET /api/v1/titles/{appid} failed", "appid", appid, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		if details == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Title not found."})
			return
		}
		writeJSON(w, http.StatusOK, details)
	})

	// GET /api/v1/titles/{appid}/similar
	mux.HandleFunc("GET /api/v1/titles/{appid}/similar", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, searchLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		appid, err := parsePathAppID(r.PathValue("appid"))
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": err.Error()})
			return
		}
		q := r.URL.Query()
		channels := parseChannelsParam(q["channels"])
		includeValve := true
		if raw := strings.TrimSpace(q.Get("include_valve_graph")); raw != "" {
			if b, err := parseBoolParam(raw); err == nil {
				includeValve = b
			} else {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "invalid include_valve_graph"})
				return
			}
		}
		limit := 20
		if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > search.MaxSearchLimit {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"detail": "limit out of range"})
				return
			}
			limit = v
		}

		res, err := deps.SearchEngine.FindSimilarTitles(r.Context(), strconv.FormatInt(appid, 10), channels, includeValve, limit)
		if err != nil {
			slog.Error("GET /api/v1/titles/{appid}/similar failed", "appid", appid, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		if res == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Title not found."})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// GET /api/v1/stats (redacts internal error strings)
	mux.HandleFunc("GET /api/v1/stats", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, readLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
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
			slog.Error("GET /api/v1/stats failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		stats.Crawler.LastError = ""
		stats.Embedder.LastError = ""
		writeJSON(w, http.StatusOK, stats)
	})

	// OAuth 2.1 Discovery + DCR + Token + Revoke (CORS enabled for browser MCP clients, never cookie-authenticated)
	if deps.OAuthServer != nil {
		prmHandler := auth.CORSMiddleware(http.HandlerFunc(deps.OAuthServer.HandleProtectedResourceMetadata))
		mux.Handle("/.well-known/oauth-protected-resource", prmHandler)
		mux.Handle("/.well-known/oauth-protected-resource/mcp", prmHandler)
		mux.Handle("/.well-known/oauth-authorization-server", auth.CORSMiddleware(http.HandlerFunc(deps.OAuthServer.HandleAuthServerMetadata)))
		mux.Handle("/oauth/register", auth.CORSMiddleware(http.HandlerFunc(deps.OAuthServer.HandleRegister)))
		mux.Handle("/oauth/token", auth.CORSMiddleware(http.HandlerFunc(deps.OAuthServer.HandleToken)))
		mux.Handle("/oauth/revoke", auth.CORSMiddleware(http.HandlerFunc(deps.OAuthServer.HandleRevoke)))
	}

	// Cookie-authenticated Auth UI & OAuth 2.1 consent routes
	if deps.AuthStore != nil && deps.SessionManager != nil && deps.PasswordHasher != nil {
		ui := newAuthUI(deps)
		ui.registerRoutes(mux)
	}

	var root http.Handler = mux
	if deps.MCPHandler != nil {
		mcpPipeline := auth.CORSMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !enforceLimit(w, r, mcpLimiter) {
				return
			}
			deps.MCPHandler.ServeHTTP(w, r)
		}))
		inner := root
		root = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" || r.URL.Path == "/mcp/" {
				mcpPipeline.ServeHTTP(w, r)
				return
			}
			inner.ServeHTTP(w, r)
		})
	}

	return securityHeadersMiddleware(root)
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", PublicCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func parsePathAppID(raw string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 1 || v > models.MaxPGInt32 {
		return 0, errors.New("appid must be an integer between 1 and 2147483647")
	}
	return v, nil
}

func parseChannelsParam(raw []string) []string {
	if len(raw) == 0 {
		return []string{"text", "visual", "audio"}
	}
	out := make([]string, 0, 3)
	seen := map[string]bool{}
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			c := strings.ToLower(strings.TrimSpace(part))
			if (c == "text" || c == "visual" || c == "audio") && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func parseBoolParam(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, errors.New("invalid boolean")
	}
}

func parseSearchQueryParams(q map[string][]string) (*models.SearchFilters, int, int, error) {
	get := func(k string) string {
		if vals := q[k]; len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
		return ""
	}
	parseOptBool := func(k string) (*bool, error) {
		raw := get(k)
		if raw == "" {
			return nil, nil
		}
		b, err := parseBoolParam(raw)
		if err != nil {
			return nil, errors.New(k + " must be a boolean")
		}
		return &b, nil
	}
	parseOptInt := func(k string) (*int, error) {
		raw := get(k)
		if raw == "" {
			return nil, nil
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			return nil, errors.New(k + " must be an integer")
		}
		return &v, nil
	}
	parseOptFloat := func(k string) (*float64, error) {
		raw := get(k)
		if raw == "" {
			return nil, nil
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New(k + " must be a finite number")
		}
		return &v, nil
	}
	parseOptDate := func(k string) (*models.DateOnly, error) {
		raw := get(k)
		if raw == "" {
			return nil, nil
		}
		d, err := models.ParseDateOnly(raw)
		if err != nil {
			return nil, errors.New(k + " " + err.Error())
		}
		return &d, nil
	}

	var err error
	f := &models.SearchFilters{Tags: q["tags"]}
	if f.HasKoreanSubtitles, err = parseOptBool("has_korean_subtitles"); err != nil {
		return nil, 0, 0, err
	}
	if f.HasKoreanAudio, err = parseOptBool("has_korean_audio"); err != nil {
		return nil, 0, 0, err
	}
	if f.MinPlaytimeHours, err = parseOptFloat("min_playtime_hours"); err != nil {
		return nil, 0, 0, err
	}
	if f.MaxPlaytimeHours, err = parseOptFloat("max_playtime_hours"); err != nil {
		return nil, 0, 0, err
	}
	if f.MinReviews, err = parseOptInt("min_reviews"); err != nil {
		return nil, 0, 0, err
	}
	if f.MaxReviews, err = parseOptInt("max_reviews"); err != nil {
		return nil, 0, 0, err
	}
	if f.MinPositivePct, err = parseOptInt("min_positive_pct"); err != nil {
		return nil, 0, 0, err
	}
	if f.MaxPriceCents, err = parseOptInt("max_price_cents"); err != nil {
		return nil, 0, 0, err
	}
	if f.IsFree, err = parseOptBool("is_free"); err != nil {
		return nil, 0, 0, err
	}
	if f.DeckVerified, err = parseOptBool("deck_verified"); err != nil {
		return nil, 0, 0, err
	}
	if f.HasDemo, err = parseOptBool("has_demo"); err != nil {
		return nil, 0, 0, err
	}
	if f.HasOST, err = parseOptBool("has_ost"); err != nil {
		return nil, 0, 0, err
	}
	if f.ReleaseAfter, err = parseOptDate("release_after"); err != nil {
		return nil, 0, 0, err
	}
	if f.ReleaseBefore, err = parseOptDate("release_before"); err != nil {
		return nil, 0, 0, err
	}
	if b, err := parseOptBool("exclude_early_access"); err != nil {
		return nil, 0, 0, err
	} else if b != nil {
		f.ExcludeEarlyAccess = *b
	}
	if b, err := parseOptBool("exclude_coming_soon"); err != nil {
		return nil, 0, 0, err
	} else if b != nil {
		f.ExcludeComingSoon = *b
	}

	if err := f.NormalizeAndValidate(); err != nil {
		return nil, 0, 0, err
	}

	limit := 20
	if raw := get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > search.MaxSearchLimit {
			return nil, 0, 0, errors.New("limit out of range")
		}
		limit = v
	}
	offset := 0
	if raw := get("offset"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 || v > search.MaxSearchOffset {
			return nil, 0, 0, errors.New("offset out of range")
		}
		offset = v
	}
	return f, limit, offset, nil
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, int, string) {
	if clVals := r.Header.Values("Content-Length"); len(clVals) > 1 {
		return nil, http.StatusBadRequest, "Invalid Content-Length header."
	} else if len(clVals) == 1 {
		n, err := strconv.ParseInt(strings.TrimSpace(clVals[0]), 10, 64)
		if err != nil || n < 0 {
			return nil, http.StatusBadRequest, "Invalid Content-Length header."
		}
		if n > maxBytes {
			return nil, http.StatusRequestEntityTooLarge, "Request body too large."
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "Failed to read request body."
	}
	if int64(len(raw)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, "Request body too large."
	}
	return raw, 0, ""
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
