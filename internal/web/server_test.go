package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/mcp"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

type fakePinger struct{ ok bool }

func (f fakePinger) Ping(context.Context) bool { return f.ok }

type fakeEngine struct{}

func (f fakeEngine) SearchTitles(_ context.Context, p search.SearchParams) (models.SearchResult, error) {
	return models.SearchResult{
		Hits:           []models.SearchHit{},
		Total:          0,
		Limit:          p.Limit,
		Offset:         p.Offset,
		ActiveChannels: []string{"fts"},
	}, nil
}
func (f fakeEngine) FindSimilarTitles(_ context.Context, _ string, _ []string, _ bool, _ int) (*models.SimilarResult, error) {
	return &models.SimilarResult{SeedTitle: models.TitleSummary{AppID: 10, Name: "Test"}, Hits: []models.SearchHit{}, ActiveChannels: []string{}}, nil
}
func (f fakeEngine) GetTitleDetails(_ context.Context, appid int64) (*models.TitleDetails, error) {
	if appid == 404 {
		return nil, nil
	}
	return &models.TitleDetails{Title: models.TitleSummary{AppID: appid, Name: "Test"}}, nil
}
func (f fakeEngine) GetTitleVisualURLs(context.Context, int64, int) ([]models.VisualAsset, error) {
	return nil, nil
}
func (f fakeEngine) GetCatalogStats(_ context.Context, cs models.CrawlerStatus, es models.EmbedderStatus) (models.CatalogStats, error) {
	return models.CatalogStats{TotalTitles: 12, Crawler: cs, Embedder: es}, nil
}

func TestPublicEndpointsCSPAndRedaction(t *testing.T) {
	mcpPub, err := mcp.NewHandler(mcp.Deps{
		SearchEngine:   fakeEngine{},
		AllowAnonymous: true,
		GlobalLimiter:  mcp.NewGlobalCostLimiter(120, 240, nil),
	})
	if err != nil {
		t.Fatal(err)
	}

	h := NewHandler(Deps{
		DB:                fakePinger{ok: true},
		GPUPinger:         fakePinger{ok: true},
		GPUConfigured:     true,
		SearchEngine:      fakeEngine{},
		MCPHandler:        mcpPub,
		MCPHealthStatus:   mcpPub.HealthStatus,
		AuthStore:         auth.NewMemoryStore(),
		OAuthServer:       auth.NewOAuthServer(auth.NewMemoryStore(), "https://steam.cubus.sh"),
		SessionManager:    auth.NewSessionManager(auth.NewMemoryStore(), true),
		PasswordHasher:    auth.NewPasswordHasher(1),
		PublicBaseURL:     "https://steam.cubus.sh",
		AllowAnonymous:    true,
		TrustProxyHeaders: true,
		GetCrawlerStatus:  func() models.CrawlerStatus { return models.CrawlerStatus{Phase: "idle", LastError: "secret internal err"} },
		GetEmbedderStatus: func() models.EmbedderStatus { return models.EmbedderStatus{LastError: "secret embed err"} },
	})

	// Favicon, apple-touch-icon, and MCP icon assets are served cleanly.
	for _, iconPath := range []string{"/favicon.ico", "/apple-touch-icon.png", "/static/icons/icon-128.png", "/static/icons/icon-dark-128.png"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, iconPath, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s expected 200 non-empty icon, got %d len=%d", iconPath, rec.Code, rec.Body.Len())
		}
	}

	// Option A: Auth UI and OAuth 2.1 routes return 404 when AllowAnonymous is true.
	for _, authPath := range []string{"/login", "/signup", "/.well-known/oauth-protected-resource", "/oauth/register"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s in anonymous mode, got %d", authPath, rec.Code)
		}
	}

	// Embedded index.html (intro & health portal) and static assets carry strict CSP.
	for _, path := range []string{"/", "/static/app.js", "/static/styles.css"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", path, rec.Code)
		}
		if rec.Header().Get("Content-Security-Policy") != PublicCSP {
			t.Fatalf("missing strict CSP on %s", path)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options on %s", path)
		}
		if path == "/" && strings.Contains(rec.Body.String(), `id="search-form"`) {
			t.Fatalf("main page should no longer contain web search form")
		}
	}

	// /healthz returns 200 ok.
	recH := httptest.NewRecorder()
	reqH := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqH.RemoteAddr = "127.0.0.1:12345"
	h.ServeHTTP(recH, reqH)
	if recH.Code != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", recH.Code)
	}

	// /api/v1/health exposes live component health, auth_mode, global rate budget, and catalog coverage without internal errors.
	recPubH := httptest.NewRecorder()
	h.ServeHTTP(recPubH, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if recPubH.Code != http.StatusOK {
		t.Fatalf("expected 200 /api/v1/health, got %d: %s", recPubH.Code, recPubH.Body.String())
	}
	if strings.Contains(recPubH.Body.String(), "secret") {
		t.Fatalf("internal error leaked on /api/v1/health: %s", recPubH.Body.String())
	}
	var pubHealth PublicHealthResponse
	if err := json.Unmarshal(recPubH.Body.Bytes(), &pubHealth); err != nil {
		t.Fatal(err)
	}
	if pubHealth.Status != "ok" || pubHealth.AuthMode != "public" ||
		pubHealth.Components.Database != "ok" || pubHealth.Components.GPU != "ok" ||
		pubHealth.RateLimit == nil || pubHealth.RateLimit.Scope != "global_cost" ||
		pubHealth.Catalog == nil || pubHealth.Catalog.TotalTitles != 12 {
		t.Fatalf("unexpected /api/v1/health payload: %+v", pubHealth)
	}

	// /api/v1/health reports degraded when GPU worker is down, and 503 when DB is down.
	hDegraded := NewHandler(Deps{
		DB:            fakePinger{ok: true},
		GPUPinger:     fakePinger{ok: false},
		GPUConfigured: true,
		SearchEngine:  fakeEngine{},
	})
	recDeg := httptest.NewRecorder()
	hDegraded.ServeHTTP(recDeg, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if recDeg.Code != http.StatusOK || !strings.Contains(recDeg.Body.String(), `"status":"degraded"`) {
		t.Fatalf("expected 200 degraded when GPU down, got %d %s", recDeg.Code, recDeg.Body.String())
	}

	hDown := NewHandler(Deps{
		DB:           fakePinger{ok: false},
		SearchEngine: fakeEngine{},
	})
	recDown := httptest.NewRecorder()
	hDown.ServeHTTP(recDown, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if recDown.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when DB down, got %d", recDown.Code)
	}

	// /api/v1/stats returns redacted PublicCatalogStats DTO.
	recS := httptest.NewRecorder()
	h.ServeHTTP(recS, httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil))
	if recS.Code != http.StatusOK {
		t.Fatalf("expected 200 /api/v1/stats, got %d", recS.Code)
	}
	statsBody := recS.Body.String()
	for _, forbidden := range []string{"secret", "last_error", "storefront_delay_ms", "runtime_settings", "current_appid", "total_429_count", "error_titles", "gpu_worker_status"} {
		if strings.Contains(statsBody, forbidden) {
			t.Fatalf("internal field %q leaked on public /api/v1/stats: %s", forbidden, statsBody)
		}
	}

	// Public web search APIs are removed (all search goes through /mcp).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/search"},
		{http.MethodGet, "/api/v1/search?q=hollow"},
		{http.MethodGet, "/api/v1/titles/10"},
		{http.MethodGet, "/api/v1/titles/10/similar"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for removed %s %s, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestBoundedRateLimiterAndProxyIP(t *testing.T) {
	now := time.Now()
	lim := NewBoundedIPRateLimiter(2, time.Minute, 3, func() time.Time { return now })

	if ok, _ := lim.Allow("1.1.1.1"); !ok {
		t.Fatal("1st request should pass")
	}
	if ok, _ := lim.Allow("1.1.1.1"); !ok {
		t.Fatal("2nd request should pass")
	}
	if ok, retry := lim.Allow("1.1.1.1"); ok || retry < 1 {
		t.Fatalf("3rd request should be rate limited, got ok=%v retry=%d", ok, retry)
	}

	// Evicts oldest when exceeding maxEntries=3.
	lim.Allow("2.2.2.2")
	lim.Allow("3.3.3.3")
	lim.Allow("4.4.4.4")
	if lim.Size() > 3 {
		t.Fatalf("limiter size exceeded bound: %d", lim.Size())
	}

	// Trusted proxy honors X-Real-IP and ignores X-Forwarded-For.
	reqProxy := httptest.NewRequest(http.MethodGet, "/", nil)
	reqProxy.RemoteAddr = "172.18.0.2:1234"
	reqProxy.Header.Set("X-Real-IP", "203.0.113.42")
	reqProxy.Header.Set("X-Forwarded-For", "9.9.9.9, 8.8.8.8")
	if ip := ExtractClientIP(reqProxy, true); ip != "203.0.113.42" {
		t.Fatalf("expected X-Real-IP 203.0.113.42, got %q", ip)
	}

	reqProxyXFFOnly := httptest.NewRequest(http.MethodGet, "/", nil)
	reqProxyXFFOnly.RemoteAddr = "172.18.0.2:1234"
	reqProxyXFFOnly.Header.Set("X-Forwarded-For", "9.9.9.9, 8.8.8.8")
	if ip := ExtractClientIP(reqProxyXFFOnly, true); ip != "172.18.0.2" {
		t.Fatalf("expected X-Forwarded-For ignored and peer IP 172.18.0.2 returned, got %q", ip)
	}

	// Untrusted peer ignores both X-Real-IP and X-Forwarded-For.
	reqDirect := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDirect.RemoteAddr = "203.0.113.10:1234"
	reqDirect.Header.Set("X-Real-IP", "1.2.3.4")
	reqDirect.Header.Set("X-Forwarded-For", "5.6.7.8")
	if ip := ExtractClientIP(reqDirect, true); ip != "203.0.113.10" {
		t.Fatalf("untrusted peer must ignore proxy headers, got %q", ip)
	}

	// IPv6 addresses in the same /64 share one rate-limit bucket.
	limV6 := NewBoundedIPRateLimiter(1, time.Minute, 16, func() time.Time { return now })
	if ok, _ := limV6.Allow("2001:db8:abcd:0012::cafe"); !ok {
		t.Fatal("1st IPv6 request should pass")
	}
	if ok, _ := limV6.Allow("2001:db8:abcd:0012:ffff::1"); ok {
		t.Fatal("2nd IPv6 request in same /64 must be rate limited")
	}
}

var csrfInputPattern = regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)

func extractHiddenCSRF(t *testing.T, html string) string {
	t.Helper()
	m := csrfInputPattern.FindStringSubmatch(html)
	if len(m) < 2 || m[1] == "" {
		t.Fatalf("failed to extract csrf_token from HTML:\n%s", html)
	}
	return m[1]
}

func TestEndToEndAuthOAuth21MCPAndRevocation(t *testing.T) {
	ctx := context.Background()
	const baseURL = "https://steam.cubus.sh"

	st := auth.NewMemoryStore()
	oauthSrv := auth.NewOAuthServer(st, baseURL)
	sessMgr := auth.NewSessionManager(st, true)
	hasher := auth.NewPasswordHasher(2)

	mcpHandler, err := mcp.NewHandler(mcp.Deps{
		SearchEngine:        fakeEngine{},
		OAuthVerifier:       oauthSrv.VerifyAccessToken,
		ResourceMetadataURL: oauthSrv.ResourceMetadataURL(),
	})
	if err != nil {
		t.Fatal(err)
	}

	h := NewHandler(Deps{
		DB:                fakePinger{ok: true},
		SearchEngine:      fakeEngine{},
		MCPHandler:        mcpHandler,
		AuthStore:         st,
		OAuthServer:       oauthSrv,
		SessionManager:    sessMgr,
		PasswordHasher:    hasher,
		PublicBaseURL:     baseURL,
		TrustProxyHeaders: true,
	})

	// 1. Discovery endpoints + CORS preflight on /mcp.
	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("GET %s unexpected: %d ACAO=%q body=%s", path, rec.Code, rec.Header().Get("Access-Control-Allow-Origin"), rec.Body.String())
		}
	}
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/mcp", nil))
	if optRec.Code != http.StatusNoContent ||
		!strings.Contains(optRec.Header().Get("Access-Control-Expose-Headers"), "WWW-Authenticate") ||
		!strings.Contains(optRec.Header().Get("Access-Control-Expose-Headers"), "Retry-After") {
		t.Fatalf("OPTIONS /mcp unexpected: %d %+v", optRec.Code, optRec.Header())
	}

	// 2. Signup creates pending user; CSRF is strictly enforced.
	getSignup := httptest.NewRecorder()
	h.ServeHTTP(getSignup, httptest.NewRequest(http.MethodGet, "/signup", nil))
	if getSignup.Code != http.StatusOK || getSignup.Header().Get("Content-Security-Policy") != AuthShellCSP {
		t.Fatalf("GET /signup unexpected: %d CSP=%q", getSignup.Code, getSignup.Header().Get("Content-Security-Policy"))
	}
	csrfCookie := getSignup.Result().Cookies()[0]
	if !csrfCookie.HttpOnly || !csrfCookie.Secure || csrfCookie.Name != "__Host-steam_csrf" {
		t.Fatalf("unexpected pre-login CSRF cookie: %+v", csrfCookie)
	}
	signupCSRF := extractHiddenCSRF(t, getSignup.Body.String())

	// Missing CSRF token -> 403.
	badSignupReq := httptest.NewRequest(http.MethodPost, "/signup", strings.NewReader(url.Values{
		"username": {"alice"},
		"password": {"correct-horse-battery-staple"},
	}.Encode()))
	badSignupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badSignupReq.AddCookie(csrfCookie)
	badSignupW := httptest.NewRecorder()
	h.ServeHTTP(badSignupW, badSignupReq)
	if badSignupW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on missing signup CSRF, got %d", badSignupW.Code)
	}

	// Valid signup -> 200 pending user.
	goodSignupReq := httptest.NewRequest(http.MethodPost, "/signup", strings.NewReader(url.Values{
		"csrf_token": {signupCSRF},
		"username":   {"alice"},
		"password":   {"correct-horse-battery-staple"},
	}.Encode()))
	goodSignupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodSignupReq.RemoteAddr = "127.0.0.1:5000"
	goodSignupReq.AddCookie(csrfCookie)
	goodSignupW := httptest.NewRecorder()
	h.ServeHTTP(goodSignupW, goodSignupReq)
	if goodSignupW.Code != http.StatusOK || !strings.Contains(goodSignupW.Body.String(), "administrator must approve") {
		t.Fatalf("valid signup failed: %d %s", goodSignupW.Code, goodSignupW.Body.String())
	}

	// 3. Pending user cannot log in.
	loginReqPending := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{
		"csrf_token": {signupCSRF},
		"username":   {"alice"},
		"password":   {"correct-horse-battery-staple"},
		"next":       {"//evil.example/phish"},
	}.Encode()))
	loginReqPending.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReqPending.RemoteAddr = "127.0.0.1:5001"
	loginReqPending.AddCookie(csrfCookie)
	loginPendingW := httptest.NewRecorder()
	h.ServeHTTP(loginPendingW, loginReqPending)
	if loginPendingW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for pending user login, got %d", loginPendingW.Code)
	}

	// 4. Admin approves alice -> login succeeds AND open redirect //evil.example is neutralized to /.
	u, err := st.GetUserByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApproveUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{
		"csrf_token": {signupCSRF},
		"username":   {"alice"},
		"password":   {"correct-horse-battery-staple"},
		"next":       {"//evil.example/phish"},
	}.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.RemoteAddr = "127.0.0.1:5002"
	loginReq.AddCookie(csrfCookie)
	loginW := httptest.NewRecorder()
	h.ServeHTTP(loginW, loginReq)
	if loginW.Code != http.StatusSeeOther || loginW.Header().Get("Location") != "/" {
		t.Fatalf("expected 303 redirect to / (open redirect neutralized), got %d Location=%q", loginW.Code, loginW.Header().Get("Location"))
	}
	var sessCookie *http.Cookie
	sessCookieCount := 0
	for _, c := range loginW.Result().Cookies() {
		if c.Name == "__Host-steam_session" {
			sessCookieCount++
			if c.Value != "" {
				sessCookie = c
			}
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure || sessCookieCount != 1 {
		t.Fatalf("expected exactly 1 secure HttpOnly __Host-steam_session Set-Cookie (got %d): %+v", sessCookieCount, loginW.Result().Cookies())
	}

	// 5. DCR + GET /oauth/authorize (unauthenticated -> redirects to /login?next=..., authenticated -> consent page with AuthorizeCSP).
	dcrReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{
		"client_name": "Claude Desktop",
		"redirect_uris": ["https://claude.ai/api/mcp/auth_callback"],
		"token_endpoint_auth_method": "none"
	}`))
	dcrReq.RemoteAddr = "127.0.0.1:5003"
	dcrW := httptest.NewRecorder()
	h.ServeHTTP(dcrW, dcrReq)
	if dcrW.Code != http.StatusCreated {
		t.Fatalf("DCR failed: %d %s", dcrW.Code, dcrW.Body.String())
	}
	var dcrResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(dcrW.Body.Bytes(), &dcrResp)

	verifier, _ := auth.RandomToken(48)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQuery := url.Values{
		"client_id":             {dcrResp.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {auth.ScopeRead},
		"resource":              {baseURL + "/mcp"},
		"state":                 {"st-42"},
	}

	// Unauthenticated GET /oauth/authorize redirects to /login?next=...
	unauthAuthzW := httptest.NewRecorder()
	h.ServeHTTP(unauthAuthzW, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authQuery.Encode(), nil))
	if unauthAuthzW.Code != http.StatusFound || !strings.HasPrefix(unauthAuthzW.Header().Get("Location"), "/login?next=") {
		t.Fatalf("expected 302 to /login?next=..., got %d %q", unauthAuthzW.Code, unauthAuthzW.Header().Get("Location"))
	}

	// Authenticated GET /oauth/authorize renders consent HTML with AuthorizeCSP (no form-action).
	authzGetReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authQuery.Encode(), nil)
	authzGetReq.AddCookie(sessCookie)
	authzGetW := httptest.NewRecorder()
	h.ServeHTTP(authzGetW, authzGetReq)
	if authzGetW.Code != http.StatusOK || authzGetW.Header().Get("Content-Security-Policy") != AuthorizeCSP {
		t.Fatalf("GET /oauth/authorize failed: %d CSP=%q", authzGetW.Code, authzGetW.Header().Get("Content-Security-Policy"))
	}
	consentCSRF := extractHiddenCSRF(t, authzGetW.Body.String())

	// POST /oauth/authorize with bad CSRF -> 403.
	badConsentForm := url.Values{}
	for k, v := range authQuery {
		badConsentForm[k] = v
	}
	badConsentForm.Set("csrf_token", "wrong-csrf")
	badConsentForm.Set("decision", "approve")
	badConsentForm.Set("granted_scope", auth.ScopeRead)
	badConsentReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(badConsentForm.Encode()))
	badConsentReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badConsentReq.AddCookie(sessCookie)
	badConsentW := httptest.NewRecorder()
	h.ServeHTTP(badConsentW, badConsentReq)
	if badConsentW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad consent CSRF, got %d", badConsentW.Code)
	}

	// POST /oauth/authorize approve -> 302 callback with code & state.
	goodConsentForm := url.Values{}
	for k, v := range authQuery {
		goodConsentForm[k] = v
	}
	goodConsentForm.Set("csrf_token", consentCSRF)
	goodConsentForm.Set("decision", "approve")
	goodConsentForm.Set("granted_scope", auth.ScopeRead)
	goodConsentReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(goodConsentForm.Encode()))
	goodConsentReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodConsentReq.AddCookie(sessCookie)
	goodConsentW := httptest.NewRecorder()
	h.ServeHTTP(goodConsentW, goodConsentReq)
	if goodConsentW.Code != http.StatusFound {
		t.Fatalf("expected 302 consent approval, got %d: %s", goodConsentW.Code, goodConsentW.Body.String())
	}
	cbURL, err := url.Parse(goodConsentW.Header().Get("Location"))
	if err != nil || cbURL.Query().Get("code") == "" || cbURL.Query().Get("state") != "st-42" {
		t.Fatalf("unexpected consent callback redirect: %q", goodConsentW.Header().Get("Location"))
	}

	// 6. Exchange code for access token -> call /mcp with Bearer token -> 200 OK.
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {dcrResp.ClientID},
		"code":          {cbURL.Query().Get("code")},
		"redirect_uri":  {"https://claude.ai/api/mcp/auth_callback"},
		"code_verifier": {verifier},
		"resource":      {baseURL + "/mcp"},
	}.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokW := httptest.NewRecorder()
	h.ServeHTTP(tokW, tokReq)
	if tokW.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token failed: %d %s", tokW.Code, tokW.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(tokW.Body.Bytes(), &tokResp)

	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpW := httptest.NewRecorder()
	h.ServeHTTP(mcpW, mcpReq)
	if mcpW.Code != http.StatusOK {
		t.Fatalf("POST /mcp with OAuth access token failed: %d %s", mcpW.Code, mcpW.Body.String())
	}

	// 7. Admin denies alice -> session AND OAuth token immediately rejected.
	if _, err := st.DenyUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	mcpAfterDenyW := httptest.NewRecorder()
	h.ServeHTTP(mcpAfterDenyW, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if mcpAfterDenyW.Code != http.StatusUnauthorized || !strings.Contains(mcpAfterDenyW.Header().Get("WWW-Authenticate"), baseURL+"/.well-known/oauth-protected-resource") {
		t.Fatalf("expected 401 with RFC 9728 header, got %d %q", mcpAfterDenyW.Code, mcpAfterDenyW.Header().Get("WWW-Authenticate"))
	}
	mcpRevokedReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	mcpRevokedReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpRevokedW := httptest.NewRecorder()
	h.ServeHTTP(mcpRevokedW, mcpRevokedReq)
	if mcpRevokedW.Code != http.StatusUnauthorized {
		t.Fatalf("expected denied user's OAuth token to get 401, got %d", mcpRevokedW.Code)
	}

	// 8. Re-approve, re-login, and test POST /logout CSRF enforcement & session invalidation.
	_, _ = st.ApproveUser(ctx, u.ID)
	loginReq2 := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{
		"csrf_token": {signupCSRF},
		"username":   {"alice"},
		"password":   {"correct-horse-battery-staple"},
	}.Encode()))
	loginReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq2.RemoteAddr = "127.0.0.1:5004"
	loginReq2.AddCookie(csrfCookie)
	loginW2 := httptest.NewRecorder()
	h.ServeHTTP(loginW2, loginReq2)
	var sessCookie2 *http.Cookie
	for _, c := range loginW2.Result().Cookies() {
		if c.Name == "__Host-steam_session" && c.Value != "" {
			sessCookie2 = c
		}
	}
	if sessCookie2 == nil {
		t.Fatal("missing session cookie on second login")
	}

	// Logout with bad CSRF -> 403.
	badLogoutReq := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(url.Values{"csrf_token": {"bad"}}.Encode()))
	badLogoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badLogoutReq.AddCookie(sessCookie2)
	badLogoutW := httptest.NewRecorder()
	h.ServeHTTP(badLogoutW, badLogoutReq)
	if badLogoutW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad logout CSRF, got %d", badLogoutW.Code)
	}

	// Extract real session CSRF via GET /oauth/authorize, then POST /logout -> 303 + session destroyed.
	authzGetReq2 := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authQuery.Encode(), nil)
	authzGetReq2.AddCookie(sessCookie2)
	authzGetW2 := httptest.NewRecorder()
	h.ServeHTTP(authzGetW2, authzGetReq2)
	sessCSRF2 := extractHiddenCSRF(t, authzGetW2.Body.String())

	logoutReq := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(url.Values{"csrf_token": {sessCSRF2}}.Encode()))
	logoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	logoutReq.AddCookie(sessCookie2)
	logoutW := httptest.NewRecorder()
	h.ServeHTTP(logoutW, logoutReq)
	if logoutW.Code != http.StatusSeeOther || logoutW.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 to /login on logout, got %d %q", logoutW.Code, logoutW.Header().Get("Location"))
	}
	if _, _, ok := sessMgr.Current(ctx, authzGetReq2); ok {
		t.Fatal("expected session destroyed in DB after logout")
	}

	// 9. /mcp global rate-limit 429 applies across different IPs and includes CORS headers.
	now := time.Now()
	mcpLimited, err := mcp.NewHandler(mcp.Deps{
		SearchEngine:   fakeEngine{},
		AllowAnonymous: true,
		GlobalLimiter:  mcp.NewGlobalCostLimiter(1.0, 1, func() time.Time { return now }),
	})
	if err != nil {
		t.Fatal(err)
	}
	hLimited := NewHandler(Deps{
		DB:                fakePinger{ok: true},
		SearchEngine:      fakeEngine{},
		MCPHandler:        mcpLimited,
		TrustProxyHeaders: true,
	})
	reqLim1 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqLim1.RemoteAddr = "198.51.100.20:1111"
	hLimited.ServeHTTP(httptest.NewRecorder(), reqLim1)
	reqLim2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	reqLim2.RemoteAddr = "203.0.113.99:2222"
	recLim2 := httptest.NewRecorder()
	hLimited.ServeHTTP(recLim2, reqLim2)
	if recLim2.Code != http.StatusTooManyRequests || recLim2.Header().Get("Access-Control-Allow-Origin") != "*" || recLim2.Header().Get("Retry-After") == "" {
		t.Fatalf("expected global 429 with CORS+Retry-After on /mcp across IPs, got %d ACAO=%q Retry-After=%q", recLim2.Code, recLim2.Header().Get("Access-Control-Allow-Origin"), recLim2.Header().Get("Retry-After"))
	}
}

func TestWebAndMCPConventions(t *testing.T) {
	const customBase = "https://custom.example.org"
	hCustom := NewHandler(Deps{
		DB:             fakePinger{ok: true},
		SearchEngine:   fakeEngine{},
		PublicBaseURL:  customBase + "/",
		AllowAnonymous: true,
	})

	// 1. robots.txt
	recRobots := httptest.NewRecorder()
	hCustom.ServeHTTP(recRobots, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if recRobots.Code != http.StatusOK {
		t.Fatalf("GET /robots.txt expected 200, got %d", recRobots.Code)
	}
	if ct := recRobots.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("GET /robots.txt unexpected Content-Type %q", ct)
	}
	if recRobots.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /robots.txt missing strict CSP")
	}
	if recRobots.Header().Get("Cache-Control") == "" {
		t.Fatalf("GET /robots.txt missing Cache-Control")
	}
	robotsBody := recRobots.Body.String()
	for _, want := range []string{
		"User-agent: *",
		"Allow: /",
		"Allow: /llms.txt",
		"Allow: /llms-full.txt",
		"Allow: /sitemap.xml",
		"Allow: /.well-known/security.txt",
		"Allow: /humans.txt",
		"Disallow: /api/",
		"Disallow: /mcp",
		"Disallow: /login",
		"Disallow: /signup",
		"Disallow: /logout",
		"Disallow: /oauth/",
		"Disallow: /healthz",
		"Sitemap: " + customBase + "/sitemap.xml",
	} {
		if !strings.Contains(robotsBody, want) {
			t.Fatalf("/robots.txt missing %q:\n%s", want, robotsBody)
		}
	}

	// 2. sitemap.xml
	recSitemap := httptest.NewRecorder()
	hCustom.ServeHTTP(recSitemap, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if recSitemap.Code != http.StatusOK {
		t.Fatalf("GET /sitemap.xml expected 200, got %d", recSitemap.Code)
	}
	if ct := recSitemap.Header().Get("Content-Type"); ct != "application/xml; charset=utf-8" {
		t.Fatalf("GET /sitemap.xml unexpected Content-Type %q", ct)
	}
	if recSitemap.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /sitemap.xml missing strict CSP")
	}
	var parsedSitemap sitemapURLSet
	if err := xml.Unmarshal(recSitemap.Body.Bytes(), &parsedSitemap); err != nil {
		t.Fatalf("invalid sitemap.xml: %v\n%s", err, recSitemap.Body.String())
	}
	wantLocs := []string{customBase + "/", customBase + "/llms.txt", customBase + "/llms-full.txt"}
	if len(parsedSitemap.URLs) != len(wantLocs) {
		t.Fatalf("sitemap.xml expected %d URLs, got %d: %+v", len(wantLocs), len(parsedSitemap.URLs), parsedSitemap.URLs)
	}
	for i, wantLoc := range wantLocs {
		if parsedSitemap.URLs[i].Loc != wantLoc {
			t.Fatalf("sitemap.xml url[%d] expected %q, got %q", i, wantLoc, parsedSitemap.URLs[i].Loc)
		}
	}

	// 3. llms.txt
	recLLMs := httptest.NewRecorder()
	hCustom.ServeHTTP(recLLMs, httptest.NewRequest(http.MethodGet, "/llms.txt", nil))
	if recLLMs.Code != http.StatusOK || recLLMs.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("GET /llms.txt unexpected status=%d ct=%q", recLLMs.Code, recLLMs.Header().Get("Content-Type"))
	}
	if recLLMs.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /llms.txt missing strict CSP")
	}
	llmsBody := recLLMs.Body.String()
	for _, want := range []string{
		"# STEAMCP",
		customBase + "/mcp",
		"Public anonymous",
		"search_titles",
		"find_similar_titles",
		"get_title_details",
		"inspect_title_visuals",
		"get_catalog_stats",
		customBase + "/api/v1/health",
		customBase + "/llms-full.txt",
	} {
		if !strings.Contains(llmsBody, want) {
			t.Fatalf("/llms.txt missing %q:\n%s", want, llmsBody)
		}
	}

	// 4. llms-full.txt
	recFull := httptest.NewRecorder()
	hCustom.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, "/llms-full.txt", nil))
	if recFull.Code != http.StatusOK || recFull.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("GET /llms-full.txt unexpected status=%d ct=%q", recFull.Code, recFull.Header().Get("Content-Type"))
	}
	if recFull.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /llms-full.txt missing strict CSP")
	}
	fullBody := recFull.Body.String()
	for _, want := range []string{
		customBase + "/mcp",
		`"method": "initialize"`,
		`"method": "tools/list"`,
		`"method": "tools/call"`,
		"BGE-M3",
		"SigLIP 2",
		"CLAP",
		"valve_graph",
		"has_korean_subtitles",
		"deck_verified",
		"release_after",
		"429 Too Many Requests",
	} {
		if !strings.Contains(fullBody, want) {
			t.Fatalf("/llms-full.txt missing %q", want)
		}
	}

	// 5. /.well-known/security.txt and /security.txt
	for _, secPath := range []string{"/.well-known/security.txt", "/security.txt"} {
		recSec := httptest.NewRecorder()
		hCustom.ServeHTTP(recSec, httptest.NewRequest(http.MethodGet, secPath, nil))
		if recSec.Code != http.StatusOK || recSec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("GET %s unexpected status=%d ct=%q", secPath, recSec.Code, recSec.Header().Get("Content-Type"))
		}
		if recSec.Header().Get("Content-Security-Policy") != PublicCSP {
			t.Fatalf("GET %s missing strict CSP", secPath)
		}
		secBody := recSec.Body.String()
		for _, want := range []string{
			"Contact: https://github.com/hanmyeonglee/steam.cubus.sh/security/advisories/new",
			"Canonical: " + customBase + "/.well-known/security.txt",
			"Preferred-Languages: ko, en",
			"Expires: 2027-12-31T00:00:00.000Z",
		} {
			if !strings.Contains(secBody, want) {
				t.Fatalf("%s missing %q:\n%s", secPath, want, secBody)
			}
		}
		if strings.Contains(secBody, "@") {
			t.Fatalf("%s must not invent an email address:\n%s", secPath, secBody)
		}
	}

	// 6. /site.webmanifest
	recManifest := httptest.NewRecorder()
	hCustom.ServeHTTP(recManifest, httptest.NewRequest(http.MethodGet, "/site.webmanifest", nil))
	if recManifest.Code != http.StatusOK || recManifest.Header().Get("Content-Type") != "application/manifest+json; charset=utf-8" {
		t.Fatalf("GET /site.webmanifest unexpected status=%d ct=%q", recManifest.Code, recManifest.Header().Get("Content-Type"))
	}
	if recManifest.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /site.webmanifest missing strict CSP")
	}
	var mf webManifest
	if err := json.Unmarshal(recManifest.Body.Bytes(), &mf); err != nil {
		t.Fatalf("invalid site.webmanifest JSON: %v", err)
	}
	if mf.Name != "STEAMCP" || mf.ShortName != "STEAMCP" || mf.StartURL != "/" ||
		mf.Display != "standalone" || mf.BackgroundColor != "#0e0e11" || mf.ThemeColor != "#0e0e11" ||
		len(mf.Icons) != 2 || mf.Icons[0].Src != "/static/icons/icon-128.png" || mf.Icons[1].Src != "/static/icons/icon-512.png" {
		t.Fatalf("unexpected site.webmanifest payload: %+v", mf)
	}

	// 7. /humans.txt
	recHumans := httptest.NewRecorder()
	hCustom.ServeHTTP(recHumans, httptest.NewRequest(http.MethodGet, "/humans.txt", nil))
	if recHumans.Code != http.StatusOK || recHumans.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("GET /humans.txt unexpected status=%d ct=%q", recHumans.Code, recHumans.Header().Get("Content-Type"))
	}
	if recHumans.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET /humans.txt missing strict CSP")
	}
	humansBody := recHumans.Body.String()
	for _, want := range []string{"STEAMCP", "steam.cubus.sh", "Go", "PostgreSQL + pgvector", "MCP Streamable HTTP"} {
		if !strings.Contains(humansBody, want) {
			t.Fatalf("/humans.txt missing %q:\n%s", want, humansBody)
		}
	}

	// 8. /.well-known/mcp/server-card.json (public mode + CORS + preflight)
	recCard := httptest.NewRecorder()
	hCustom.ServeHTTP(recCard, httptest.NewRequest(http.MethodGet, "/.well-known/mcp/server-card.json", nil))
	if recCard.Code != http.StatusOK || recCard.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("GET server-card unexpected status=%d ct=%q", recCard.Code, recCard.Header().Get("Content-Type"))
	}
	if recCard.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("server-card missing CORS ACAO header: %+v", recCard.Header())
	}
	if recCard.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("server-card missing strict CSP")
	}
	var card mcpServerCard
	if err := json.Unmarshal(recCard.Body.Bytes(), &card); err != nil {
		t.Fatalf("invalid server-card JSON: %v", err)
	}
	if card.Schema != serverCardSchemaURL ||
		card.Name != "sh.cubus.steam/steamcp" ||
		card.Title != "STEAMCP" ||
		card.Version != mcp.ServerVersion ||
		card.WebsiteURL != customBase ||
		len(card.Remotes) != 1 ||
		card.Remotes[0].Type != "streamable-http" ||
		card.Remotes[0].URL != customBase+"/mcp" ||
		len(card.Remotes[0].SupportedProtocolVersions) == 0 ||
		card.Capabilities.Extensions[mcp.SkillsExtensionID] == nil {
		t.Fatalf("unexpected SEP-2127 server-card payload: %+v", card)
	}
	// Per SEP-2127, server cards must not bake a static tools array.
	var rawCard map[string]any
	if err := json.Unmarshal(recCard.Body.Bytes(), &rawCard); err != nil {
		t.Fatal(err)
	}
	if _, hasStaticTools := rawCard["tools"]; hasStaticTools {
		t.Fatalf("SEP-2127 server-card must not embed static tools list: %s", recCard.Body.String())
	}
	authMeta, _ := card.Meta["sh.cubus/authentication"].(map[string]any)
	if authMeta["mode"] != "public" || card.Meta["sh.cubus/documentationUrl"] != customBase+"/llms.txt" || card.Meta["sh.cubus/healthUrl"] != customBase+"/api/v1/health" {
		t.Fatalf("unexpected server-card _meta: %+v", card.Meta)
	}

	// CORS preflight OPTIONS -> 204; POST -> 405.
	recOpt := httptest.NewRecorder()
	hCustom.ServeHTTP(recOpt, httptest.NewRequest(http.MethodOptions, "/.well-known/mcp/server-card.json", nil))
	if recOpt.Code != http.StatusNoContent || recOpt.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("OPTIONS server-card expected 204 + CORS, got %d %+v", recOpt.Code, recOpt.Header())
	}
	recPost := httptest.NewRecorder()
	hCustom.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/.well-known/mcp/server-card.json", nil))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST server-card expected 405, got %d", recPost.Code)
	}

	// 9. Fallback PublicBaseURL (empty -> https://steam.cubus.sh) + oauth2 mode when AllowAnonymous is false.
	hDefaultOAuth := NewHandler(Deps{
		DB:             fakePinger{ok: true},
		SearchEngine:   fakeEngine{},
		PublicBaseURL:  "",
		AllowAnonymous: false,
	})
	recDefRobots := httptest.NewRecorder()
	hDefaultOAuth.ServeHTTP(recDefRobots, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if !strings.Contains(recDefRobots.Body.String(), "Sitemap: https://steam.cubus.sh/sitemap.xml") {
		t.Fatalf("empty PublicBaseURL did not fall back to https://steam.cubus.sh in /robots.txt")
	}
	recOAuthCard := httptest.NewRecorder()
	hDefaultOAuth.ServeHTTP(recOAuthCard, httptest.NewRequest(http.MethodGet, "/.well-known/mcp/server-card.json", nil))
	var oauthCard mcpServerCard
	if err := json.Unmarshal(recOAuthCard.Body.Bytes(), &oauthCard); err != nil {
		t.Fatal(err)
	}
	oauthMeta, _ := oauthCard.Meta["sh.cubus/authentication"].(map[string]any)
	if len(oauthCard.Remotes) != 1 || oauthCard.Remotes[0].URL != "https://steam.cubus.sh/mcp" ||
		oauthMeta["mode"] != "oauth2" ||
		oauthMeta["resourceMetadataUrl"] != "https://steam.cubus.sh/.well-known/oauth-protected-resource" {
		t.Fatalf("unexpected oauth2 server-card: %+v", oauthCard)
	}
	recOAuthLLMs := httptest.NewRecorder()
	hDefaultOAuth.ServeHTTP(recOAuthLLMs, httptest.NewRequest(http.MethodGet, "/llms.txt", nil))
	if !strings.Contains(recOAuthLLMs.Body.String(), "OAuth 2.1") {
		t.Fatalf("expected OAuth 2.1 auth mode in /llms.txt when AllowAnonymous=false")
	}

	// 10. Rate limiting via readLimiter on convention endpoints.
	now := time.Now()
	hRL := NewHandler(Deps{
		DB:           fakePinger{ok: true},
		SearchEngine: fakeEngine{},
		ReadLimiter:  NewBoundedIPRateLimiter(1, time.Minute, 16, func() time.Time { return now }),
	})
	r1 := httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
	r1.RemoteAddr = "198.51.100.7:4321"
	w1 := httptest.NewRecorder()
	hRL.ServeHTTP(w1, r1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first /robots.txt expected 200, got %d", w1.Code)
	}
	r2 := httptest.NewRequest(http.MethodGet, "/.well-known/mcp/server-card.json", nil)
	r2.RemoteAddr = "198.51.100.7:4322"
	w2 := httptest.NewRecorder()
	hRL.ServeHTTP(w2, r2)
	if w2.Code != http.StatusTooManyRequests || w2.Header().Get("Retry-After") == "" {
		t.Fatalf("second convention request expected 429 + Retry-After, got %d Retry-After=%q", w2.Code, w2.Header().Get("Retry-After"))
	}

	// 11. index.html <head> convention tags.
	recIdx := httptest.NewRecorder()
	hDefaultOAuth.ServeHTTP(recIdx, httptest.NewRequest(http.MethodGet, "/", nil))
	if recIdx.Code != http.StatusOK || recIdx.Header().Get("Content-Security-Policy") != PublicCSP {
		t.Fatalf("GET / expected 200 + strict CSP, got %d", recIdx.Code)
	}
	idxHTML := recIdx.Body.String()
	for _, want := range []string{
		`<meta name="description"`,
		`<meta name="theme-color" content="#0e0e11">`,
		`<link rel="canonical" href="https://steam.cubus.sh/">`,
		`<link rel="manifest" href="/site.webmanifest">`,
		`<link rel="author" href="/humans.txt">`,
		`<meta property="og:type" content="website">`,
		`<meta property="og:site_name" content="STEAMCP">`,
		`<meta property="og:title"`,
		`<meta property="og:description"`,
		`<meta property="og:url" content="https://steam.cubus.sh/">`,
		`<meta property="og:image" content="https://steam.cubus.sh/static/icons/icon-512.png">`,
		`<meta name="twitter:card"`,
		`<meta name="twitter:title"`,
		`<meta name="twitter:description"`,
		`<meta name="twitter:image" content="https://steam.cubus.sh/static/icons/icon-512.png">`,
	} {
		if !strings.Contains(idxHTML, want) {
			t.Fatalf("index.html missing head tag %q", want)
		}
	}
}

type countingPinger struct {
	calls        atomic.Int32
	delay        time.Duration
	sawCanceled  atomic.Bool
	lastHasDL    atomic.Bool
	lastRemMS    atomic.Int64
}

func (p *countingPinger) Ping(ctx context.Context) bool {
	p.calls.Add(1)
	if dl, ok := ctx.Deadline(); ok {
		p.lastHasDL.Store(true)
		p.lastRemMS.Store(time.Until(dl).Milliseconds())
	}
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			p.sawCanceled.Store(true)
			return false
		}
	}
	return ctx.Err() == nil
}

func TestHealthSingleflightStaticHardeningAndLiveConventions(t *testing.T) {
	// 1. Singleflight coalescing + detached 3s probe context on /api/v1/health.
	dbPing := &countingPinger{delay: 40 * time.Millisecond}
	customMCP, err := mcp.NewHandler(mcp.Deps{
		SearchEngine:   fakeEngine{},
		AllowAnonymous: true,
		GlobalLimiter:  mcp.NewGlobalCostLimiter(77, 500, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Deps{
		DB:              dbPing,
		SearchEngine:    fakeEngine{},
		MCPHandler:      customMCP,
		MCPHealthStatus: customMCP.HealthStatus,
		AllowAnonymous:  true,
	})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if idx == 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				// Cancel leader caller immediately; detached probe must still succeed.
				cancel()
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
		}(i)
	}
	wg.Wait()
	if got := dbPing.calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce 6 concurrent health probes into 1 DB ping, got %d", got)
	}
	if dbPing.sawCanceled.Load() {
		t.Fatal("detached health probe must not be canceled when caller context cancels")
	}

	// 2. /healthz applies 2s deadline to DB.Ping.
	hzPing := &countingPinger{}
	hHZ := NewHandler(Deps{DB: hzPing})
	reqHZ := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqHZ.RemoteAddr = "127.0.0.1:4444"
	recHZ := httptest.NewRecorder()
	hHZ.ServeHTTP(recHZ, reqHZ)
	if recHZ.Code != http.StatusOK || !hzPing.lastHasDL.Load() || hzPing.lastRemMS.Load() > 2100 {
		t.Fatalf("expected /healthz 200 with <=2s ping deadline, got code=%d hasDL=%v remMS=%d", recHZ.Code, hzPing.lastHasDL.Load(), hzPing.lastRemMS.Load())
	}

	// 3. Nil SearchEngine guard on /api/v1/stats returns 503 safely.
	recNilStats := httptest.NewRecorder()
	hHZ.ServeHTTP(recNilStats, httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil))
	if recNilStats.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when SearchEngine is nil, got %d", recNilStats.Code)
	}

	// 4. /static/ disables directory listing, blocks /static/index.html, and requires exact hash for immutable.
	for _, blocked := range []string{"/static/", "/static/icons/", "/static/icons", "/static/index.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, blocked, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d", blocked, rec.Code)
		}
	}
	recWrongVer := httptest.NewRecorder()
	h.ServeHTTP(recWrongVer, httptest.NewRequest(http.MethodGet, "/static/styles.css?v=bogus", nil))
	if recWrongVer.Code != http.StatusOK || strings.Contains(recWrongVer.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("bogus version query must not receive immutable Cache-Control, got %d %q", recWrongVer.Code, recWrongVer.Header().Get("Cache-Control"))
	}
	recIdx := httptest.NewRecorder()
	h.ServeHTTP(recIdx, httptest.NewRequest(http.MethodGet, "/", nil))
	reVer := regexp.MustCompile(`/static/styles\.css\?v=([0-9a-f]+)`)
	m := reVer.FindStringSubmatch(recIdx.Body.String())
	if len(m) < 2 {
		t.Fatalf("failed to find versioned styles.css in index.html")
	}
	recExactVer := httptest.NewRecorder()
	h.ServeHTTP(recExactVer, httptest.NewRequest(http.MethodGet, "/static/styles.css?v="+m[1], nil))
	if recExactVer.Code != http.StatusOK || !strings.Contains(recExactVer.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("exact cssVer query expected immutable Cache-Control, got %d %q", recExactVer.Code, recExactVer.Header().Get("Cache-Control"))
	}

	// 5. llms-full.txt reflects live MCPHealthStatus rate-limit config (burst 500, refill 77).
	recFull := httptest.NewRecorder()
	h.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, "/llms-full.txt", nil))
	if !strings.Contains(recFull.Body.String(), "burst capacity 500 tokens, steady refill 77 tokens/second") {
		t.Fatalf("expected live rate-limit budget in llms-full.txt:\n%s", recFull.Body.String())
	}
}
