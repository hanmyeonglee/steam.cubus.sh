package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/models"
)

type fakeAdminStore struct {
	rt models.RuntimeSettings
}

func (f *fakeAdminStore) GetRuntimeSettings(context.Context) (models.RuntimeSettings, error) {
	return f.rt, nil
}
func (f *fakeAdminStore) UpdateRuntimeSettings(_ context.Context, p db.RuntimeSettingsPatch) (models.RuntimeSettings, error) {
	if p.CrawlerEnabled != nil {
		f.rt.CrawlerEnabled = *p.CrawlerEnabled
	}
	if p.StorefrontDelayMS != nil {
		f.rt.StorefrontDelayMS = *p.StorefrontDelayMS
	}
	if p.EmbedderEnabled != nil {
		f.rt.EmbedderEnabled = *p.EmbedderEnabled
	}
	return f.rt, nil
}

func TestLoadConfigAndResolveBindAddr(t *testing.T) {
	// Disabled when ADMIN_BIND_CIDR is unset.
	base := config.Default()
	acfg, err := LoadConfig(base)
	if err != nil || acfg.Enabled {
		t.Fatalf("expected disabled admin config, got enabled=%v err=%v", acfg.Enabled, err)
	}

	// Single-host /32 allow CIDR works without token.
	base.AdminBindCIDR = "172.31.0.0/24"
	base.AdminAllowCIDR = "172.31.0.2/32"
	acfg, err = LoadConfig(base)
	if err != nil || !acfg.Enabled {
		t.Fatalf("expected enabled admin config, err=%v", err)
	}
	bindAddr, err := ResolveBindAddr(acfg, []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("172.31.0.129"),
	})
	if err != nil || bindAddr != "172.31.0.129:9090" {
		t.Fatalf("unexpected bind addr: %q err=%v", bindAddr, err)
	}

	// Reject /24 allow CIDR without token, catch-all /0, placeholder token, port collision.
	badCases := []func(c *config.Config){
		func(c *config.Config) { c.AdminBindCIDR = "172.31.0.0/24"; c.AdminAllowCIDR = "" },
		func(c *config.Config) { c.AdminBindCIDR = "172.31.0.0/24"; c.AdminAllowCIDR = "172.31.0.0/24" },
		func(c *config.Config) { c.AdminBindCIDR = "0.0.0.0/0"; c.AdminAllowCIDR = "172.31.0.2/32" },
		func(c *config.Config) { c.AdminBindCIDR = "172.31.0.0/24"; c.AdminAllowCIDR = "172.31.0.2/32"; c.AdminAPIToken = "changeme" },
		func(c *config.Config) { c.AdminBindCIDR = "172.31.0.0/24"; c.AdminAllowCIDR = "172.31.0.2/32"; c.AdminPort = 8000 },
	}
	for i, mutate := range badCases {
		c := config.Default()
		mutate(&c)
		if _, err := LoadConfig(c); err == nil {
			t.Fatalf("case %d: expected LoadConfig error", i)
		}
	}
}

func TestAdminGuardCIDRIgnoresXFFAndSettingsContract(t *testing.T) {
	cfg := config.Default()
	cfg.AdminBindCIDR = "172.31.0.0/24"
	cfg.AdminAllowCIDR = "172.31.0.2/32"
	cfg.AdminAPIToken = "secret-admin-token-123456"
	acfg, err := LoadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	store := &fakeAdminStore{rt: models.RuntimeSettings{CrawlerEnabled: true, StorefrontDelayMS: 1500, EmbedderEnabled: false}}
	var callbackDelay int
	h, err := NewHandler(HandlerDeps{
		Config:                   acfg,
		SettingsStore:            store,
		OnStorefrontDelayUpdated: func(ms int) { callbackDelay = ms },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Spoofed X-Forwarded-For from unauthorized peer must be rejected with 403.
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/settings", nil)
	req.RemoteAddr = "10.0.0.5:43210"
	req.Header.Set("X-Forwarded-For", "172.31.0.2")
	req.Header.Set("Authorization", "Bearer secret-admin-token-123456")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized peer even with spoofed XFF, got %d", rec.Code)
	}

	// Authorized peer without token gets 401.
	req2 := httptest.NewRequest(http.MethodGet, "/admin/v1/settings", nil)
	req2.RemoteAddr = "172.31.0.2:43210"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", rec2.Code)
	}

	// Manifest returns settings_schema with 3 keys (no embedder_device).
	reqM := httptest.NewRequest(http.MethodGet, "/admin/v1/manifest", nil)
	reqM.RemoteAddr = "172.31.0.2:43210"
	reqM.Header.Set("Authorization", "Bearer secret-admin-token-123456")
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, reqM)
	if recM.Code != http.StatusOK || strings.Contains(recM.Body.String(), "embedder_device") {
		t.Fatalf("unexpected manifest response %d: %s", recM.Code, recM.Body.String())
	}

	// PATCH rejects embedder_device as unknown field (422) and duplicate keys (400).
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"embedder_device":"cuda"}`, http.StatusUnprocessableEntity},
		{`{"storefront_delay_ms":100}`, http.StatusUnprocessableEntity},
		{`{"crawler_enabled":true,"crawler_enabled":false}`, http.StatusBadRequest},
		{`{}`, http.StatusUnprocessableEntity},
	} {
		reqP := httptest.NewRequest(http.MethodPatch, "/admin/v1/settings", strings.NewReader(tc.body))
		reqP.RemoteAddr = "172.31.0.2:43210"
		reqP.Header.Set("Authorization", "Bearer secret-admin-token-123456")
		recP := httptest.NewRecorder()
		h.ServeHTTP(recP, reqP)
		if recP.Code != tc.code {
			t.Fatalf("body %s: expected %d, got %d (%s)", tc.body, tc.code, recP.Code, recP.Body.String())
		}
	}

	// Valid PATCH updates flat settings and invokes callback.
	reqOK := httptest.NewRequest(http.MethodPatch, "/admin/v1/settings", strings.NewReader(`{"storefront_delay_ms":2500,"embedder_enabled":true}`))
	reqOK.RemoteAddr = "172.31.0.2:43210"
	reqOK.Header.Set("Authorization", "Bearer secret-admin-token-123456")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var flat map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &flat); err != nil {
		t.Fatal(err)
	}
	if flat["embedder_enabled"] != true || int(flat["storefront_delay_ms"].(float64)) != 2500 || callbackDelay != 2500 {
		t.Fatalf("unexpected flat settings: %v callback=%d", flat, callbackDelay)
	}
	if len(flat) != 3 {
		t.Fatalf("expected strictly 3 flat settings keys, got %v", flat)
	}
}

func TestAdminUsersLifecycleAndRevocation(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AdminBindCIDR = "172.31.0.0/24"
	cfg.AdminAllowCIDR = "172.31.0.2/32"
	cfg.AdminAPIToken = "secret-admin-token-123456"
	acfg, err := LoadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	memStore := auth.NewMemoryStore()
	u, err := memStore.CreateUser(ctx, "bob", "$argon2id$v=19$m=65536,t=3,p=1$salt$secret-hash-must-not-leak", models.UserStatusPending)
	if err != nil {
		t.Fatal(err)
	}

	h, err := NewHandler(HandlerDeps{
		Config:        acfg,
		SettingsStore: &fakeAdminStore{},
		UserStore:     memStore,
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = "172.31.0.2:43210"
		req.Header.Set("Authorization", "Bearer secret-admin-token-123456")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Manifest advertises users capability, user_capabilities, empty user_columns, and user endpoints.
	recM := call(http.MethodGet, "/admin/v1/manifest")
	if recM.Code != http.StatusOK {
		t.Fatalf("manifest failed: %d", recM.Code)
	}
	var man struct {
		Capabilities     []string          `json:"capabilities"`
		UserCapabilities map[string]bool   `json:"user_capabilities"`
		Endpoints        map[string]string `json:"endpoints"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &man); err != nil {
		t.Fatal(err)
	}
	if !man.UserCapabilities["approve"] || !man.UserCapabilities["deny"] {
		t.Fatalf("expected approve/deny user_capabilities, got %+v", man.UserCapabilities)
	}
	if man.Endpoints["users_list"] != "GET /admin/v1/users" ||
		man.Endpoints["user_approve"] != "POST /admin/v1/users/{id}/approve" ||
		man.Endpoints["user_deny"] != "POST /admin/v1/users/{id}/deny" {
		t.Fatalf("unexpected manifest endpoints: %+v", man.Endpoints)
	}

	// GET /admin/v1/users returns pending user and NEVER exposes password_hash.
	recL := call(http.MethodGet, "/admin/v1/users")
	if recL.Code != http.StatusOK {
		t.Fatalf("list users failed: %d %s", recL.Code, recL.Body.String())
	}
	if strings.Contains(recL.Body.String(), "password_hash") || strings.Contains(recL.Body.String(), "secret-hash") {
		t.Fatalf("password hash leaked in /admin/v1/users: %s", recL.Body.String())
	}

	// Invalid status filter returns 400.
	if recBad := call(http.MethodGet, "/admin/v1/users?status=bogus"); recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid status filter, got %d", recBad.Code)
	}

	// Approve user -> status becomes active.
	recApp := call(http.MethodPost, "/admin/v1/users/"+u.ID+"/approve")
	if recApp.Code != http.StatusOK || !strings.Contains(recApp.Body.String(), `"status":"active"`) {
		t.Fatalf("approve failed: %d %s", recApp.Code, recApp.Body.String())
	}

	// Create active session + OAuth token for bob, then deny via Admin API.
	rawSess := "session-secret-token"
	_ = memStore.CreateUserSession(ctx, models.UserSession{
		TokenHash: auth.SHA256Bytes(rawSess),
		UserID:    u.ID,
		CSRFToken: "csrf-123",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	rawOAuth := "oauth-secret-token"
	famID, _ := models.NewUUIDv4()
	_ = memStore.CreateOAuthToken(ctx, models.OAuthToken{
		FamilyID:        famID,
		AccessTokenHash: auth.SHA256Bytes(rawOAuth),
		ClientID:        "cli-1",
		UserID:          u.ID,
		Scope:           auth.ScopeRead,
		Resource:        "https://steam.cubus.sh/mcp",
		AccessExpiresAt: time.Now().UTC().Add(time.Hour),
	})

	recDeny := call(http.MethodPost, "/admin/v1/users/"+u.ID+"/deny")
	if recDeny.Code != http.StatusOK || !strings.Contains(recDeny.Body.String(), `"status":"denied"`) {
		t.Fatalf("deny failed: %d %s", recDeny.Code, recDeny.Body.String())
	}
	if _, _, err := memStore.GetUserSession(ctx, auth.SHA256Bytes(rawSess)); err == nil {
		t.Fatal("expected user session deleted immediately on deny")
	}
	if _, _, err := memStore.GetActiveAccessToken(ctx, auth.SHA256Bytes(rawOAuth)); err == nil {
		t.Fatal("expected OAuth token revoked immediately on deny")
	}

	// Unknown user ID returns 404.
	if rec404 := call(http.MethodPost, "/admin/v1/users/00000000-0000-0000-0000-000000000000/approve"); rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown user approve, got %d", rec404.Code)
	}
}
