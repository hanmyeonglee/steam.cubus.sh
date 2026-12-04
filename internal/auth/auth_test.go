package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"steam.cubus.sh/internal/models"
)

func makePKCEPair(t *testing.T) (verifier, challenge string) {
	t.Helper()
	v, err := RandomToken(48)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(v))
	return v, base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestPasswordHasherBoundsAndConcurrency(t *testing.T) {
	h := NewPasswordHasher(1)
	ctx := context.Background()

	if _, err := h.Hash(ctx, "short11byte"); !errors.Is(err, ErrPasswordTooShort) {
		t.Fatalf("expected ErrPasswordTooShort, got %v", err)
	}
	if _, err := h.Hash(ctx, strings.Repeat("a", 129)); !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("expected ErrPasswordTooLong, got %v", err)
	}

	encoded, err := h.Hash(ctx, "correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("Hash failed: %v", err)
	}
	ok, err := h.Verify(ctx, "correct-horse-battery-staple", encoded)
	if err != nil || !ok {
		t.Fatalf("Verify valid password failed: ok=%v err=%v", ok, err)
	}
	ok, err = h.Verify(ctx, "wrong-password-12345", encoded)
	if err != nil || ok {
		t.Fatalf("Verify wrong password should be false: ok=%v err=%v", ok, err)
	}
	if err := h.VerifyDummy(ctx, "any-password"); err != nil {
		t.Fatalf("VerifyDummy failed: %v", err)
	}

	h.sem <- struct{}{}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = h.Verify(canceledCtx, "correct-horse-battery-staple", encoded)
	<-h.sem
	if !errors.Is(err, ErrHasherBusy) {
		t.Fatalf("expected ErrHasherBusy when semaphore saturated, got %v", err)
	}
}

func TestExtractClientIPAndRateLimitKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/login", nil)
	req.RemoteAddr = "172.18.0.5:54321"
	req.Header.Set("X-Real-IP", "203.0.113.42")
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.42")
	if got := ExtractClientIP(req); got.String() != "203.0.113.42" {
		t.Fatalf("expected X-Real-IP 203.0.113.42, got %s", got)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/login", nil)
	req2.RemoteAddr = "198.51.100.9:12345"
	req2.Header.Set("X-Real-IP", "1.2.3.4")
	if got := ExtractClientIP(req2); got.String() != "198.51.100.9" {
		t.Fatalf("expected RemoteAddr 198.51.100.9, got %s", got)
	}

	req3 := httptest.NewRequest(http.MethodPost, "/login", nil)
	req3.RemoteAddr = "127.0.0.1:12345"
	req3.Header.Set("X-Real-IP", "2001:db8:abcd:0012::cafe")
	req4 := httptest.NewRequest(http.MethodPost, "/login", nil)
	req4.RemoteAddr = "127.0.0.1:12345"
	req4.Header.Set("X-Real-IP", "2001:db8:abcd:0012:ffff::1")
	if RateLimitIPKey(ExtractClientIP(req3)) != RateLimitIPKey(ExtractClientIP(req4)) {
		t.Fatal("expected same /64 bucket for IPv6 peers")
	}
}

func TestSessionCookieAndSafeNextPath(t *testing.T) {
	st := NewMemoryStore()
	httpsMgr := NewSessionManager(st, true)
	if httpsMgr.SessionCookieName() != "__Host-steam_session" {
		t.Fatalf("expected __Host- cookie prefix on HTTPS, got %q", httpsMgr.SessionCookieName())
	}
	httpMgr := NewSessionManager(st, false)
	if httpMgr.SessionCookieName() != "steam_session" {
		t.Fatalf("expected unprefixed cookie on local HTTP, got %q", httpMgr.SessionCookieName())
	}

	for _, safe := range []string{"/", "/oauth/authorize?client_id=abc&state=1"} {
		if got := SafeNextPath(safe); got != safe {
			t.Fatalf("SafeNextPath(%q) = %q, want %q", safe, got, safe)
		}
	}
	for _, unsafe := range []string{"//evil.com", `/\evil.com`, "https://evil.com/", "/admin/v1/users", "/oauth/authorize\r\nX: 1"} {
		if got := SafeNextPath(unsafe); got != "/" {
			t.Fatalf("SafeNextPath(%q) = %q, want /", unsafe, got)
		}
	}
}

func TestOAuth21FullLifecycleAndSecurityInvariants(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	user, err := st.CreateUser(ctx, "alice", "hash", models.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}

	oauth := NewOAuthServer(st, "https://steam.cubus.sh")

	// 0. Discovery endpoints (RFC 9728 & RFC 8414).
	prmRec := httptest.NewRecorder()
	oauth.HandleProtectedResourceMetadata(prmRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	if prmRec.Code != http.StatusOK || !strings.Contains(prmRec.Body.String(), `"resource":"https://steam.cubus.sh/mcp"`) || !strings.Contains(prmRec.Body.String(), `"steam:read"`) {
		t.Fatalf("unexpected PRM: %d %s", prmRec.Code, prmRec.Body.String())
	}

	asRec := httptest.NewRecorder()
	oauth.HandleAuthServerMetadata(asRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if asRec.Code != http.StatusOK || !strings.Contains(asRec.Body.String(), `"code_challenge_methods_supported":["S256"]`) || !strings.Contains(asRec.Body.String(), `"token_endpoint_auth_methods_supported":["none"]`) {
		t.Fatalf("unexpected AS metadata: %d %s", asRec.Code, asRec.Body.String())
	}

	// 1. DCR rejects invalid redirect URIs, non-none auth methods, and oversized bodies.
	for _, badBody := range []string{
		`{"client_name":"Bad","redirect_uris":["http://127.0.0.1.evil.com/callback"]}`,
		`{"client_name":"Bad","redirect_uris":["http://example.com/callback"]}`,
		`{"client_name":"Bad","redirect_uris":["https://client.example/cb#frag"]}`,
		`{"client_name":"Bad","redirect_uris":["https://client.example/cb#"]}`,
		`{"client_name":"Bad","redirect_uris":["http://127.0.0.1:99999/cb"]}`,
		`{"client_name":"Bad","redirect_uris":["http://127.0.0.1:/cb"]}`,
		`{"client_name":"Bad","redirect_uris":["https://client.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(badBody))
		r.RemoteAddr = "127.0.0.1:9000"
		w := httptest.NewRecorder()
		oauth.HandleRegister(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d (%s)", badBody, w.Code, w.Body.String())
		}
	}
	bigDCR := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"`+strings.Repeat("a", 9000)+`","redirect_uris":["https://client.example/cb"]}`))
	bigDCR.RemoteAddr = "127.0.0.1:9002"
	bigW := httptest.NewRecorder()
	oauth.HandleRegister(bigW, bigDCR)
	if bigW.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized DCR body, got %d", bigW.Code)
	}

	// 2. DCR succeeds with 201 Created for loopback + HTTPS callbacks.
	goodDCR := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewBufferString(`{
		"client_name":"Test MCP Client",
		"redirect_uris":["http://127.0.0.1/callback", "https://claude.ai/api/mcp/auth_callback"],
		"token_endpoint_auth_method":"none"
	}`))
	goodDCR.RemoteAddr = "127.0.0.1:9003"
	rec := httptest.NewRecorder()
	oauth.HandleRegister(rec, goodDCR)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created from DCR, got %d: %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("invalid DCR response: %s", rec.Body.String())
	}

	// 3. ValidateAuthorizeParams security checks.
	verifier, challenge := makePKCEPair(t)
	badParams := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1.evil.com/callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	_, err = oauth.ValidateAuthorizeParams(httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil), badParams)
	var authErr *AuthorizeError
	if err == nil || errors.As(err, &authErr) {
		t.Fatalf("expected non-redirectable plain error for unregistered redirect_uri, got %#v", err)
	}

	// PKCE downgrade (plain) rejected with redirectable invalid_request.
	plainPKCE := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:54321/callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"plain"},
	}
	_, err = oauth.ValidateAuthorizeParams(httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil), plainPKCE)
	if !errors.As(err, &authErr) || authErr.Code != "invalid_request" {
		t.Fatalf("expected redirectable invalid_request for plain PKCE, got %#v", err)
	}

	// Resource mismatch rejected with redirectable invalid_target.
	badResParams := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:54321/callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"https://other.cubus.sh/mcp"},
	}
	_, err = oauth.ValidateAuthorizeParams(httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil), badResParams)
	if !errors.As(err, &authErr) || authErr.Code != "invalid_target" {
		t.Fatalf("expected redirectable invalid_target error, got %#v", err)
	}

	tokenCall := func(form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		oauth.HandleToken(w, r)
		return w
	}

	// PKCE S256 verifier mismatch rejected at /oauth/token.
	goodParams := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:54321/callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"xyz"},
		"scope":                 {ScopeRead},
		"resource":              {"https://steam.cubus.sh/mcp"},
	}
	reqObj := httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil)
	authReqBadPKCE, err := oauth.ValidateAuthorizeParams(reqObj, goodParams)
	if err != nil {
		t.Fatal(err)
	}
	redirBadPKCE, err := oauth.IssueAuthorizationCode(reqObj, authReqBadPKCE, user.ID, []string{ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	uBadPKCE, _ := url.Parse(redirBadPKCE)
	wrongVerifier, _ := makePKCEPair(t)
	badVerRec := tokenCall(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {uBadPKCE.Query().Get("code")},
		"redirect_uri":  {"http://127.0.0.1:54321/callback"},
		"code_verifier": {wrongVerifier},
		"resource":      {"https://steam.cubus.sh/mcp"},
	})
	if badVerRec.Code != http.StatusBadRequest || !strings.Contains(badVerRec.Body.String(), "invalid_grant") {
		t.Fatalf("expected 400 invalid_grant on PKCE mismatch, got %d %s", badVerRec.Code, badVerRec.Body.String())
	}

	// 4. Valid authorize + token exchange + VerifyAccessToken.
	authReq, err := oauth.ValidateAuthorizeParams(reqObj, goodParams)
	if err != nil {
		t.Fatalf("ValidateAuthorizeParams failed: %v", err)
	}
	redirectTarget, err := oauth.IssueAuthorizationCode(reqObj, authReq, user.ID, []string{ScopeRead})
	if err != nil {
		t.Fatalf("IssueAuthorizationCode failed: %v", err)
	}
	parsedRedirect, _ := url.Parse(redirectTarget)
	code := parsedRedirect.Query().Get("code")
	if code == "" || parsedRedirect.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected authorize redirect: %s", redirectTarget)
	}

	tokRec := tokenCall(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:54321/callback"},
		"code_verifier": {verifier},
		"resource":      {"https://steam.cubus.sh/mcp"},
	})
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token exchange failed: %d %s", tokRec.Code, tokRec.Body.String())
	}
	var tok1 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tok1); err != nil {
		t.Fatal(err)
	}
	if ok, err := oauth.VerifyAccessToken(ctx, tok1.AccessToken); err != nil || !ok {
		t.Fatalf("VerifyAccessToken failed: ok=%v err=%v", ok, err)
	}

	// 5. Replaying authorization code MUST fail AND revoke the token family!
	replayCodeRec := tokenCall(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:54321/callback"},
		"code_verifier": {verifier},
	})
	if replayCodeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on auth code replay, got %d", replayCodeRec.Code)
	}
	if ok, err := oauth.VerifyAccessToken(ctx, tok1.AccessToken); err != nil || ok {
		t.Fatalf("expected access token revoked after auth code replay, got ok=%v err=%v", ok, err)
	}

	// 6. Fresh auth code -> refresh rotation + refresh token replay detection revoking family.
	v2, c2 := makePKCEPair(t)
	goodParams.Set("code_challenge", c2)
	authReq2, err := oauth.ValidateAuthorizeParams(reqObj, goodParams)
	if err != nil {
		t.Fatal(err)
	}
	redir2, err := oauth.IssueAuthorizationCode(reqObj, authReq2, user.ID, []string{ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(redir2)
	tokRec2 := tokenCall(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {u2.Query().Get("code")},
		"redirect_uri":  {"http://127.0.0.1:54321/callback"},
		"code_verifier": {v2},
	})
	if tokRec2.Code != http.StatusOK {
		t.Fatalf("second token exchange failed: %d %s", tokRec2.Code, tokRec2.Body.String())
	}
	var tok2 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(tokRec2.Body.Bytes(), &tok2)

	// Legitimate refresh rotation succeeds.
	rotRec := tokenCall(url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {regResp.ClientID},
		"refresh_token": {tok2.RefreshToken},
	})
	if rotRec.Code != http.StatusOK {
		t.Fatalf("refresh rotation failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var tok3 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rotRec.Body.Bytes(), &tok3)
	if ok, _ := oauth.VerifyAccessToken(ctx, tok3.AccessToken); !ok {
		t.Fatal("expected rotated access token to be valid")
	}

	// Reusing old tok2.RefreshToken MUST fail AND revoke tok3.AccessToken!
	reuseRec := tokenCall(url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {regResp.ClientID},
		"refresh_token": {tok2.RefreshToken},
	})
	if reuseRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on refresh token reuse, got %d", reuseRec.Code)
	}
	if ok, _ := oauth.VerifyAccessToken(ctx, tok3.AccessToken); ok {
		t.Fatal("expected rotated family's new access token to be revoked on refresh token reuse")
	}

	// 7. RFC 7009 revocation endpoint revokes active token.
	rawActive, _ := RandomToken(32)
	famID, _ := models.NewUUIDv4()
	_ = st.CreateOAuthToken(ctx, models.OAuthToken{
		FamilyID:        famID,
		AccessTokenHash: SHA256Bytes(rawActive),
		ClientID:        regResp.ClientID,
		UserID:          user.ID,
		Scope:           ScopeRead,
		Resource:        oauth.ResourceURL(),
		AccessExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	revReq := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{
		"client_id": {regResp.ClientID},
		"token":     {rawActive},
	}.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revW := httptest.NewRecorder()
	oauth.HandleRevoke(revW, revReq)
	if revW.Code != http.StatusOK {
		t.Fatalf("expected 200 from /oauth/revoke, got %d", revW.Code)
	}
	if ok, _ := oauth.VerifyAccessToken(ctx, rawActive); ok {
		t.Fatal("expected revoked token to fail verification")
	}

	// 8. DenyUser immediately revokes sessions and OAuth tokens.
	rawTokForDeny, _ := RandomToken(32)
	famID2, _ := models.NewUUIDv4()
	_ = st.CreateOAuthToken(ctx, models.OAuthToken{
		FamilyID:        famID2,
		AccessTokenHash: SHA256Bytes(rawTokForDeny),
		ClientID:        regResp.ClientID,
		UserID:          user.ID,
		Scope:           ScopeRead,
		Resource:        oauth.ResourceURL(),
		AccessExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	sessMgr := NewSessionManager(st, false)
	sessW := httptest.NewRecorder()
	if _, err := sessMgr.Create(ctx, sessW, user.ID); err != nil {
		t.Fatal(err)
	}
	sessCookie := sessW.Result().Cookies()[0]

	if _, err := st.DenyUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := oauth.VerifyAccessToken(ctx, rawTokForDeny); ok {
		t.Fatal("expected denied user's OAuth token to be revoked immediately")
	}
	chkReq := httptest.NewRequest(http.MethodGet, "/", nil)
	chkReq.AddCookie(sessCookie)
	if _, _, ok := sessMgr.Current(ctx, chkReq); ok {
		t.Fatal("expected denied user's session to be revoked immediately")
	}

	// 9. Denied user cannot persist new sessions or OAuth tokens (closes TOCTOU with DenyUser).
	if err := st.CreateUserSession(ctx, models.UserSession{
		TokenHash: SHA256Bytes("post-deny-sess"),
		UserID:    user.ID,
		CSRFToken: "csrf",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); !errors.Is(err, models.ErrUserInactive) {
		t.Fatalf("expected ErrUserInactive creating session for denied user, got %v", err)
	}
	famID3, _ := models.NewUUIDv4()
	if err := st.CreateOAuthToken(ctx, models.OAuthToken{
		FamilyID:        famID3,
		AccessTokenHash: SHA256Bytes("post-deny-tok"),
		ClientID:        regResp.ClientID,
		UserID:          user.ID,
		Scope:           ScopeRead,
		Resource:        oauth.ResourceURL(),
		AccessExpiresAt: time.Now().UTC().Add(time.Hour),
	}); !errors.Is(err, models.ErrUserInactive) {
		t.Fatalf("expected ErrUserInactive creating token for denied user, got %v", err)
	}
}

func TestOAuthReviewHardeningRegressions(t *testing.T) {
	st := NewMemoryStore()
	// Uppercase / default-port PUBLIC_BASE_URL canonicalizes cleanly.
	oauth := NewOAuthServer(st, "HTTPS://STEAM.CUBUS.SH:443/")
	if oauth.IssuerURL() != "https://steam.cubus.sh" || oauth.ResourceURL() != "https://steam.cubus.sh/mcp" {
		t.Fatalf("unexpected canonical issuer/resource: %q / %q", oauth.IssuerURL(), oauth.ResourceURL())
	}

	// Percent-encoded path equivalence is rejected on loopback redirect_uri matching.
	if MatchRegisteredRedirectURI([]string{"http://127.0.0.1/callback"}, "http://127.0.0.1:54321/%63allback") {
		t.Fatal("expected percent-encoded loopback path to be rejected")
	}

	// Oversized /oauth/revoke returns 413 Request Entity Too Large.
	bigRevoke := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader("client_id=abc&token="+strings.Repeat("x", 9000)))
	bigRevoke.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bigRevoke.RemoteAddr = "127.0.0.1:8100"
	bigRevW := httptest.NewRecorder()
	oauth.HandleRevoke(bigRevW, bigRevoke)
	if bigRevW.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized /oauth/revoke body, got %d", bigRevW.Code)
	}

	// Per-IP rate limiting on /oauth/token and /oauth/revoke returns 429 with Retry-After.
	oauth.tokenIPLimiter = NewLimiter(1, 1)
	r1 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=authorization_code"))
	r1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r1.RemoteAddr = "198.51.100.7:1000"
	w1 := httptest.NewRecorder()
	oauth.HandleToken(w1, r1)
	r2 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=authorization_code"))
	r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r2.RemoteAddr = "198.51.100.7:1001"
	w2 := httptest.NewRecorder()
	oauth.HandleToken(w2, r2)
	if w2.Code != http.StatusTooManyRequests || w2.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After on /oauth/token, got %d %q", w2.Code, w2.Header().Get("Retry-After"))
	}

	oauth.revokeIPLimiter = NewLimiter(1, 1)
	rv1 := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader("client_id=none"))
	rv1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rv1.RemoteAddr = "198.51.100.8:1000"
	oauth.HandleRevoke(httptest.NewRecorder(), rv1)
	rv2 := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader("client_id=none"))
	rv2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rv2.RemoteAddr = "198.51.100.8:1001"
	rvw2 := httptest.NewRecorder()
	oauth.HandleRevoke(rvw2, rv2)
	if rvw2.Code != http.StatusTooManyRequests || rvw2.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After on /oauth/revoke, got %d %q", rvw2.Code, rvw2.Header().Get("Retry-After"))
	}

	// Limiter checks existing key BEFORE evicting when saturated (prevents resetting throttled caller).
	lim := NewLimiter(1, 1)
	lim.maxEntries = 2
	now := time.Now()
	lim.nowFn = func() time.Time { return now }
	if !lim.Allow("throttled") {
		t.Fatal("first call for throttled should pass")
	}
	now = now.Add(time.Second)
	if !lim.Allow("other") {
		t.Fatal("first call for other should pass")
	}
	// Map is now at maxEntries=2; repeated calls for "throttled" must remain throttled (not evicted).
	if lim.Allow("throttled") {
		t.Fatal("existing throttled key must not be evicted before lookup")
	}
}
