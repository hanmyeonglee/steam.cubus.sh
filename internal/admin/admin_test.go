package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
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

type fakeSearchEngine struct {
	stats models.CatalogStats
	err   error
}

func (f *fakeSearchEngine) SearchTitles(context.Context, search.SearchParams) (models.SearchResult, error) {
	return models.SearchResult{}, nil
}
func (f *fakeSearchEngine) FindSimilarTitles(context.Context, string, []string, bool, int) (*models.SimilarResult, error) {
	return nil, nil
}
func (f *fakeSearchEngine) GetTitleDetails(context.Context, int64) (*models.TitleDetails, error) {
	return nil, nil
}
func (f *fakeSearchEngine) GetTitleVisualURLs(context.Context, int64, int) ([]models.VisualAsset, error) {
	return nil, nil
}
func (f *fakeSearchEngine) GetCatalogStats(_ context.Context, cs models.CrawlerStatus, es models.EmbedderStatus) (models.CatalogStats, error) {
	if f.err != nil {
		return models.CatalogStats{}, f.err
	}
	st := f.stats
	st.Crawler = cs
	st.Embedder = es
	return st, nil
}

func TestAdminManifestAndStatsContract(t *testing.T) {
	cfg := config.Default()
	cfg.AdminBindCIDR = "172.31.0.0/24"
	cfg.AdminAllowCIDR = "172.31.0.2/32"
	cfg.AdminAPIToken = "secret-admin-token-123456"
	acfg, err := LoadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	appid := int64(620)
	activeCh := "text"
	last429 := time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC)

	eng := &fakeSearchEngine{
		stats: models.CatalogStats{
			TotalTitles:          2000,
			BasicSynced:          1700,
			DetailsSynced:        900,
			ReviewsSynced:        650,
			ExtrasSynced:         400,
			RelatedAppsCount:     120,
			TagsCount:            450,
			ReviewsCount:         18500,
			AchievementsCount:    3400,
			PatchNotesCount:      900,
			SimilarTitlesCount:   1200,
			TextEmbedded:         800,
			VisualEmbeddedTitles: 300,
			VisualEmbeddedFrames: 1234,
			AudioEmbedded:        150,
			ErrorTitles:          7,
			RuntimeSettings: models.RuntimeSettings{
				CrawlerEnabled:    true,
				StorefrontDelayMS: 1500,
				EmbedderEnabled:   true,
			},
			Last429At:     &last429,
			Total429Count: 3,
		},
	}

	h, err := NewHandler(HandlerDeps{
		Config:        acfg,
		SettingsStore: &fakeAdminStore{},
		SearchEngine:  eng,
		GetCrawlerStatus: func() models.CrawlerStatus {
			return models.CrawlerStatus{
				Running:      true,
				Phase:        "basic_browse_batch",
				CurrentAppID: &appid,
			}
		},
		GetEmbedderStatus: func() models.EmbedderStatus {
			return models.EmbedderStatus{
				Running:         true,
				ActiveChannel:   &activeCh,
				GPUWorkerStatus: "ok",
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "172.31.0.2:43210"
		req.Header.Set("Authorization", "Bearer secret-admin-token-123456")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Manifest advertises users, settings, stats capabilities and stats endpoint.
	recM := call("/admin/v1/manifest")
	if recM.Code != http.StatusOK {
		t.Fatalf("manifest failed: %d %s", recM.Code, recM.Body.String())
	}
	var man struct {
		Capabilities []string          `json:"capabilities"`
		Endpoints    map[string]string `json:"endpoints"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &man); err != nil {
		t.Fatal(err)
	}
	expectedCaps := []string{"users", "settings", "stats"}
	if !slices.Equal(man.Capabilities, expectedCaps) {
		t.Fatalf("expected capabilities %v, got %v", expectedCaps, man.Capabilities)
	}
	if man.Endpoints["stats"] != "GET /admin/v1/stats" {
		t.Fatalf("expected endpoints.stats GET /admin/v1/stats, got %q", man.Endpoints["stats"])
	}

	// GET /admin/v1/stats preserves all legacy fields and adds summary, progress, metrics.
	recS := call("/admin/v1/stats")
	if recS.Code != http.StatusOK {
		t.Fatalf("stats failed: %d %s", recS.Code, recS.Body.String())
	}
	bodyStr := recS.Body.String()
	if strings.Contains(bodyStr, "secret-admin-token-123456") {
		t.Fatalf("admin token leaked in /admin/v1/stats: %s", bodyStr)
	}

	var raw map[string]any
	if err := json.Unmarshal(recS.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, legacyKey := range []string{
		"total_titles", "basic_synced", "details_synced", "reviews_synced", "extras_synced",
		"related_apps_count", "tags_count", "reviews_count", "achievements_count",
		"patch_notes_count", "similar_titles_count", "text_embedded",
		"visual_embedded_titles", "visual_embedded_frames", "audio_embedded",
		"error_titles", "runtime_settings", "crawler", "embedder",
		"last_429_at", "total_429_count",
	} {
		if _, ok := raw[legacyKey]; !ok {
			t.Fatalf("missing backward-compatible key %q in /admin/v1/stats", legacyKey)
		}
	}

	var resp AdminStatsResponse
	if err := json.Unmarshal(recS.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TotalTitles != 2000 || resp.BasicSynced != 1700 || resp.VisualEmbeddedFrames != 1234 {
		t.Fatalf("unexpected legacy stats fields: %+v", resp.CatalogStats)
	}
	if resp.Summary != "2000 titles · crawler: running (basic_browse_batch) · embedder: running (text)" {
		t.Fatalf("unexpected summary: %q", resp.Summary)
	}

	expectedProgress := []StatsProgressItem{
		{Label: "Basic Sync (Tags & Summary)", Current: 1700, Total: 2000, Detail: "phase: basic_browse_batch · appid 620"},
		{Label: "Details (EN/KO & GIFs)", Current: 900, Total: 2000, Detail: ""},
		{Label: "Reviews & Playtime", Current: 650, Total: 2000, Detail: ""},
		{Label: "Extras (Similar / Achievements / Deck)", Current: 400, Total: 2000, Detail: ""},
		{Label: "Text Embedding (bge-m3)", Current: 800, Total: 2000, Detail: ""},
		{Label: "Visual Embedding (SigLIP 2)", Current: 300, Total: 2000, Detail: "1234 frames"},
		{Label: "Audio Embedding (CLAP)", Current: 150, Total: 2000, Detail: ""},
	}
	if !slices.Equal(resp.Progress, expectedProgress) {
		t.Fatalf("progress mismatch:\ngot:  %+v\nwant: %+v", resp.Progress, expectedProgress)
	}

	expectedMetrics := []StatsMetricItem{
		{Label: "Crawler", Value: "running (basic_browse_batch)"},
		{Label: "Embedder", Value: "running (text)"},
		{Label: "GPU Worker", Value: "ok"},
		{Label: "Tags", Value: "450"},
		{Label: "Reviews Collected", Value: "18500"},
		{Label: "Error Titles", Value: "7"},
		{Label: "429 Backoffs", Value: "3"},
		{Label: "Last 429", Value: "2026-12-04T01:02:03Z"},
	}
	if !slices.Equal(resp.Metrics, expectedMetrics) {
		t.Fatalf("metrics mismatch:\ngot:  %+v\nwant: %+v", resp.Metrics, expectedMetrics)
	}
}

func TestAdminStatsEdgeCasesAndErrors(t *testing.T) {
	cfg := config.Default()
	cfg.AdminBindCIDR = "172.31.0.0/24"
	cfg.AdminAllowCIDR = "172.31.0.2/32"
	acfg, err := LoadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Zero totals, nil pointers, stopped/paused states, and negative count clamping.
	zeroResp := buildAdminStatsResponse(models.CatalogStats{
		TotalTitles:          0,
		BasicSynced:          -5,
		VisualEmbeddedFrames: -1,
		Crawler:              models.CrawlerStatus{Running: false, Phase: ""},
		Embedder:             models.EmbedderStatus{Running: false, ActiveChannel: nil, GPUWorkerStatus: ""},
		Last429At:            nil,
	})
	if zeroResp.Summary != "0 titles · crawler: stopped · embedder: stopped" {
		t.Fatalf("unexpected zero summary: %q", zeroResp.Summary)
	}
	if zeroResp.Progress[0].Current != 0 || zeroResp.Progress[0].Total != 0 || zeroResp.Progress[0].Detail != "phase: idle" {
		t.Fatalf("unexpected zero progress[0]: %+v", zeroResp.Progress[0])
	}
	if zeroResp.Progress[5].Detail != "0 frames" {
		t.Fatalf("unexpected zero visual detail: %q", zeroResp.Progress[5].Detail)
	}
	if zeroResp.Metrics[2].Value != "unknown" || zeroResp.Metrics[7].Value != "none" {
		t.Fatalf("unexpected zero metrics: %+v", zeroResp.Metrics)
	}

	// Paused worker states.
	pausedResp := buildAdminStatsResponse(models.CatalogStats{
		TotalTitles: 10,
		RuntimeSettings: models.RuntimeSettings{
			CrawlerEnabled:  false,
			EmbedderEnabled: false,
		},
		Crawler:  models.CrawlerStatus{Running: true, Phase: "paused"},
		Embedder: models.EmbedderStatus{Running: true, ActiveChannel: nil, GPUWorkerStatus: "gpu_worker_unavailable"},
	})
	if pausedResp.Metrics[0].Value != "paused" || pausedResp.Metrics[1].Value != "paused" || pausedResp.Metrics[2].Value != "gpu_worker_unavailable" {
		t.Fatalf("unexpected paused metrics: %+v", pausedResp.Metrics)
	}

	// 2. Nil SearchEngine returns 503 cleanly instead of panicking.
	hNil, err := NewHandler(HandlerDeps{
		Config:        acfg,
		SettingsStore: &fakeAdminStore{},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqNil := httptest.NewRequest(http.MethodGet, "/admin/v1/stats", nil)
	reqNil.RemoteAddr = "172.31.0.2:43210"
	recNil := httptest.NewRecorder()
	hNil.ServeHTTP(recNil, reqNil)
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when SearchEngine is nil, got %d", recNil.Code)
	}

	// 3. SearchEngine error returns 500 without leaking raw error text.
	hErr, err := NewHandler(HandlerDeps{
		Config:        acfg,
		SettingsStore: &fakeAdminStore{},
		SearchEngine:  &fakeSearchEngine{err: errors.New("db password=supersecret failed")},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqErr := httptest.NewRequest(http.MethodGet, "/admin/v1/stats", nil)
	reqErr.RemoteAddr = "172.31.0.2:43210"
	recErr := httptest.NewRecorder()
	hErr.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on stats error, got %d", recErr.Code)
	}
	if strings.Contains(recErr.Body.String(), "supersecret") {
		t.Fatalf("internal error leaked in /admin/v1/stats response: %s", recErr.Body.String())
	}
}

func TestAdminDisableUsersManifestAnd404(t *testing.T) {
	cfg := config.Default()
	cfg.AdminBindCIDR = "172.31.0.0/24"
	cfg.AdminAllowCIDR = "172.31.0.2/32"
	acfg, err := LoadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(HandlerDeps{
		Config:        acfg,
		SettingsStore: &fakeAdminStore{},
		UserStore:     auth.NewMemoryStore(),
		DisableUsers:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	reqM := httptest.NewRequest(http.MethodGet, "/admin/v1/manifest", nil)
	reqM.RemoteAddr = "172.31.0.2:43210"
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, reqM)
	if recM.Code != http.StatusOK {
		t.Fatalf("manifest failed: %d %s", recM.Code, recM.Body.String())
	}
	var man struct {
		Capabilities []string          `json:"capabilities"`
		Endpoints    map[string]string `json:"endpoints"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &man); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(man.Capabilities, []string{"settings", "stats"}) {
		t.Fatalf("expected capabilities [settings stats], got %v", man.Capabilities)
	}
	if _, ok := man.Endpoints["users_list"]; ok {
		t.Fatalf("expected users_list omitted from manifest when DisableUsers=true")
	}

	reqU := httptest.NewRequest(http.MethodGet, "/admin/v1/users", nil)
	reqU.RemoteAddr = "172.31.0.2:43210"
	recU := httptest.NewRecorder()
	h.ServeHTTP(recU, reqU)
	if recU.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /admin/v1/users when DisableUsers=true, got %d", recU.Code)
	}
}
