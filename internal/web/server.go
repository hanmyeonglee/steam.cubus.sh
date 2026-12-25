package web

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/mcp"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

//go:embed static/* templates/*.html
var staticFS embed.FS

const (
	MaxRateLimitEntries = 10_000
	healthCacheTTL      = 3 * time.Second
)

// PublicCSP matches the strict Content-Security-Policy for the steam.cubus.sh intro & health portal.
const PublicCSP = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data:; " +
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

// ExtractClientIP resolves real client IP from X-Real-IP only when the TCP peer is a trusted proxy.
func ExtractClientIP(r *http.Request, trustProxyHeaders bool) string {
	peerIP, ok := parseIP(r.RemoteAddr)
	if trustProxyHeaders && ok && isTrustedProxyIP(peerIP) {
		xRealIPs := r.Header.Values("X-Real-IP")
		if len(xRealIPs) == 1 {
			if addr, ok := parseIP(xRealIPs[0]); ok {
				return addr.String()
			}
		}
	}
	if ok {
		return peerIP.String()
	}
	return "unknown"
}

// normalizeRateLimitKey buckets IPv4 by /32 and IPv6 by /64 to prevent IPv6 rotation bypasses.
func normalizeRateLimitKey(key string) string {
	if addr, err := netip.ParseAddr(key); err == nil {
		u := addr.Unmap()
		if u.Is6() {
			return netip.PrefixFrom(u, 64).Masked().String()
		}
		return u.String()
	}
	return key
}

type bucketEntry struct {
	key    string
	tokens float64
	lastTS time.Time
}

// BoundedIPRateLimiter is a thread-safe LRU-bounded per-IP token bucket limiter for non-MCP public endpoints.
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
	key = normalizeRateLimitKey(key)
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

// DBPinger checks PostgreSQL health for /healthz and /api/v1/health.
type DBPinger interface {
	Ping(ctx context.Context) bool
}

// GPUPinger checks centralized gpu-worker reachability for /api/v1/health.
type GPUPinger interface {
	Ping(ctx context.Context) bool
}

// PublicHealthResponse is the non-sensitive payload returned by GET /api/v1/health.
type PublicHealthResponse struct {
	Status        string               `json:"status"`
	CheckedAt     string               `json:"checked_at"`
	UptimeSeconds int64                `json:"uptime_seconds"`
	MCPEndpoint   string               `json:"mcp_endpoint"`
	AuthMode      string               `json:"auth_mode"`
	Components    PublicComponents     `json:"components"`
	RateLimit     *mcp.RateLimitStatus `json:"rate_limit,omitempty"`
	Catalog       *PublicCatalogHealth `json:"catalog,omitempty"`
}

type PublicComponents struct {
	Database string             `json:"database"`
	GPU      string             `json:"gpu_worker"`
	Crawler  PublicWorkerHealth `json:"crawler"`
	Embedder PublicWorkerHealth `json:"embedder"`
}

type PublicWorkerHealth struct {
	Phase   string `json:"phase"`
	Enabled bool   `json:"enabled"`
}

type PublicCatalogHealth struct {
	TotalTitles          int `json:"total_titles"`
	TextEmbedded         int `json:"text_embedded"`
	VisualEmbeddedTitles int `json:"visual_embedded_titles"`
	VisualEmbeddedFrames int `json:"visual_embedded_frames"`
	AudioEmbedded        int `json:"audio_embedded"`
	ReviewsCount         int `json:"reviews_count"`
	TagsCount            int `json:"tags_count"`
}

// Deps wires dependencies for the public HTTP server (:8000).
type Deps struct {
	DB                DBPinger
	GPUPinger         GPUPinger
	GPUConfigured     bool
	SearchEngine      search.Engine
	MCPHandler        http.Handler
	MCPHealthStatus   func() mcp.HealthSnapshot
	AuthStore         auth.Store
	OAuthServer       *auth.OAuthServer
	SessionManager    *auth.SessionManager
	PasswordHasher    *auth.PasswordHasher
	PublicBaseURL     string
	AllowAnonymous    bool
	IsMaintenance     func() bool
	GetCrawlerStatus  func() models.CrawlerStatus
	GetEmbedderStatus func() models.EmbedderStatus
	ReadLimiter       *BoundedIPRateLimiter
	TrustProxyHeaders bool
}

type probeSnapshot struct {
	dbOK  bool
	gpuOK bool
	stats *models.CatalogStats
}

type probeCall struct {
	done chan struct{}
	res  probeSnapshot
}

type cachedHealth struct {
	mu       sync.Mutex
	expires  time.Time
	hasCache bool
	cached   probeSnapshot
	inflight *probeCall
}

// NewHandler constructs the public HTTP handler with the intro/health portal,
// /api/v1/health & /api/v1/stats, OAuth 2.1 endpoints, and direct /mcp dispatch
// governed exclusively by MCP's global cost-based rate limiter (no per-IP MCP limit).
func NewHandler(deps Deps) http.Handler {
	startedAt := time.Now()
	readLimiter := deps.ReadLimiter
	if readLimiter == nil {
		readLimiter = NewBoundedIPRateLimiter(120, time.Minute, MaxRateLimitEntries, nil)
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
		rel := strings.TrimPrefix(r.URL.Path, "/static/")
		if rel == "" || strings.HasSuffix(rel, "/") || strings.Contains(rel, "..") || path.Base(rel) == "index.html" {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(subStatic, rel)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query().Get("v")
		if (rel == "styles.css" && cssVer != "0" && v == cssVer) ||
			(rel == "app.js" && jsVer != "0" && v == jsVer) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileSrv.ServeHTTP(w, r)
	})

	faviconICO, _ := fs.ReadFile(subStatic, "icons/favicon.ico")
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		if len(faviconICO) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(faviconICO)
	})
	appleTouchIcon, _ := fs.ReadFile(subStatic, "icons/apple-touch-icon.png")
	mux.HandleFunc("GET /apple-touch-icon.png", func(w http.ResponseWriter, r *http.Request) {
		if len(appleTouchIcon) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(appleTouchIcon)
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
		pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if deps.DB != nil && deps.DB.Ping(pingCtx) {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
	})

	var hCache cachedHealth
	readCachedProbes := func(callerCtx context.Context) (bool, bool, *models.CatalogStats) {
		hCache.mu.Lock()
		if hCache.hasCache && time.Now().Before(hCache.expires) {
			snap := hCache.cached
			hCache.mu.Unlock()
			return snap.dbOK, snap.gpuOK, snap.stats
		}
		if call := hCache.inflight; call != nil {
			hCache.mu.Unlock()
			select {
			case <-call.done:
				return call.res.dbOK, call.res.gpuOK, call.res.stats
			case <-callerCtx.Done():
				return false, false, nil
			}
		}
		call := &probeCall{done: make(chan struct{})}
		hCache.inflight = call
		hCache.mu.Unlock()

		// Run probe on a detached timeout so caller cancellation never aborts or poisons shared cache.
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelProbe()

		var snap probeSnapshot
		defer func() {
			call.res = snap
			hCache.mu.Lock()
			if probeCtx.Err() == nil {
				hCache.cached = snap
				hCache.hasCache = true
				hCache.expires = time.Now().Add(healthCacheTTL)
			}
			if hCache.inflight == call {
				hCache.inflight = nil
			}
			hCache.mu.Unlock()
			close(call.done)
		}()

		snap.dbOK = deps.DB != nil && deps.DB.Ping(probeCtx)
		snap.gpuOK = deps.GPUConfigured && deps.GPUPinger != nil && deps.GPUPinger.Ping(probeCtx)

		if snap.dbOK && deps.SearchEngine != nil {
			cs := models.CrawlerStatus{Phase: "idle"}
			if deps.GetCrawlerStatus != nil {
				cs = deps.GetCrawlerStatus()
			}
			es := models.EmbedderStatus{}
			if deps.GetEmbedderStatus != nil {
				es = deps.GetEmbedderStatus()
			}
			if st, err := deps.SearchEngine.GetCatalogStats(probeCtx, cs, es); err == nil {
				st.Crawler.LastError = ""
				st.Embedder.LastError = ""
				snap.stats = &st
			} else {
				slog.Warn("public health catalog stats lookup failed", "err", err)
			}
		}
		return snap.dbOK, snap.gpuOK, snap.stats
	}

	baseURL := resolvePublicBaseURL(deps.PublicBaseURL)
	mcpEndpoint := baseURL + "/mcp"

	registerConventionRoutes(mux, deps, baseURL, readLimiter, enforceLimit)

	// GET /api/v1/health (public status & live MCP global budget telemetry)
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, readLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")

		dbOK, gpuOK, st := readCachedProbes(r.Context())
		dbState := "unhealthy"
		if dbOK {
			dbState = "ok"
		}
		gpuState := "disabled"
		if deps.GPUConfigured {
			if gpuOK {
				gpuState = "ok"
			} else {
				gpuState = "degraded"
			}
		}

		cs := models.CrawlerStatus{Phase: "idle"}
		if deps.GetCrawlerStatus != nil {
			cs = deps.GetCrawlerStatus()
		}
		if cs.Phase == "" {
			cs.Phase = "idle"
		}
		es := models.EmbedderStatus{}
		if deps.GetEmbedderStatus != nil {
			es = deps.GetEmbedderStatus()
		}
		inMaintenance := deps.IsMaintenance != nil && deps.IsMaintenance()
		embedPhase := "idle"
		if inMaintenance {
			if es.ActiveChannel != nil && strings.TrimSpace(*es.ActiveChannel) != "" {
				embedPhase = "batch · " + strings.TrimSpace(*es.ActiveChannel)
			} else {
				embedPhase = "batch (00:00 UTC)"
			}
		} else if es.ActiveChannel != nil && strings.TrimSpace(*es.ActiveChannel) != "" {
			embedPhase = strings.TrimSpace(*es.ActiveChannel)
		} else if es.Running {
			embedPhase = "scheduled (00:00 UTC)"
		}

		overall := "ok"
		if !dbOK {
			overall = "unhealthy"
		} else if inMaintenance {
			overall = "maintenance"
		} else if deps.GPUConfigured && !gpuOK {
			overall = "degraded"
		}

		authMode := "oauth_or_bearer"
		var rlStatus *mcp.RateLimitStatus
		if deps.MCPHealthStatus != nil {
			snap := deps.MCPHealthStatus()
			if snap.AllowAnonymous {
				authMode = "public"
			}
			rl := snap.RateLimit
			rlStatus = &rl
			if overall == "ok" && rl.LoadState == "saturated" {
				overall = "degraded"
			}
		}

		resp := PublicHealthResponse{
			Status:        overall,
			CheckedAt:     time.Now().UTC().Format(time.RFC3339),
			UptimeSeconds: int64(time.Since(startedAt).Seconds()),
			MCPEndpoint:   mcpEndpoint,
			AuthMode:      authMode,
			Components: PublicComponents{
				Database: dbState,
				GPU:      gpuState,
				Crawler: PublicWorkerHealth{
					Phase:   cs.Phase,
					Enabled: st != nil && st.RuntimeSettings.CrawlerEnabled,
				},
				Embedder: PublicWorkerHealth{
					Phase:   embedPhase,
					Enabled: st != nil && st.RuntimeSettings.EmbedderEnabled,
				},
			},
			RateLimit: rlStatus,
		}
		if st != nil {
			resp.Catalog = &PublicCatalogHealth{
				TotalTitles:          st.TotalTitles,
				TextEmbedded:         st.TextEmbedded,
				VisualEmbeddedTitles: st.VisualEmbeddedTitles,
				VisualEmbeddedFrames: st.VisualEmbeddedFrames,
				AudioEmbedded:        st.AudioEmbedded,
				ReviewsCount:         st.ReviewsCount,
				TagsCount:            st.TagsCount,
			}
		}

		httpStatus := http.StatusOK
		if !dbOK {
			httpStatus = http.StatusServiceUnavailable
		}
		writeJSON(w, httpStatus, resp)
	})

	// GET /api/v1/stats (returns redacted PublicCatalogStats DTO only)
	mux.HandleFunc("GET /api/v1/stats", func(w http.ResponseWriter, r *http.Request) {
		if !enforceLimit(w, r, readLimiter) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if deps.SearchEngine == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "Search engine unavailable."})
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
			slog.Error("GET /api/v1/stats failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "Internal server error."})
			return
		}
		writeJSON(w, http.StatusOK, stats.ToPublic())
	})

	// OAuth 2.1 & Auth UI routes are disabled in anonymous public MCP mode (Option A).
	if !deps.AllowAnonymous {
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
			ui := newAuthUI(deps, cssVer)
			ui.registerRoutes(mux)
		}
	}

	var root http.Handler = mux
	if deps.MCPHandler != nil {
		// No per-IP rate limiter on /mcp; MCP handler enforces its global cost-based limiter.
		mcpPipeline := auth.CORSMiddleware(deps.MCPHandler)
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

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
