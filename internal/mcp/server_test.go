package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/models"
	"steam.cubus.sh/internal/search"
)

type fakeSearchEngine struct{}

func (f *fakeSearchEngine) SearchTitles(_ context.Context, p search.SearchParams) (models.SearchResult, error) {
	return models.SearchResult{
		Hits: []models.SearchHit{{
			Title:        models.TitleSummary{AppID: 367520, Name: "Hollow Knight"},
			RRFScore:     0.03,
			ChannelRanks: map[string]int{"fts": 1},
		}},
		Total:          1,
		Limit:          p.Limit,
		Offset:         p.Offset,
		ActiveChannels: []string{"fts"},
	}, nil
}

func (f *fakeSearchEngine) FindSimilarTitles(_ context.Context, _ string, _ []string, _ bool, _ int) (*models.SimilarResult, error) {
	return &models.SimilarResult{
		SeedTitle:      models.TitleSummary{AppID: 367520, Name: "Hollow Knight"},
		Hits:           []models.SearchHit{},
		ActiveChannels: []string{"valve_graph"},
	}, nil
}

func (f *fakeSearchEngine) GetTitleDetails(_ context.Context, appid int64) (*models.TitleDetails, error) {
	return &models.TitleDetails{Title: models.TitleSummary{AppID: appid, Name: "Hollow Knight"}}, nil
}

func (f *fakeSearchEngine) GetTitleVisualURLs(_ context.Context, _ int64, _ int) ([]models.VisualAsset, error) {
	return []models.VisualAsset{
		{Kind: "screenshot", URL: "https://shared.fastly.steamstatic.com/ss1.png"},
	}, nil
}

func (f *fakeSearchEngine) GetCatalogStats(_ context.Context, cs models.CrawlerStatus, es models.EmbedderStatus) (models.CatalogStats, error) {
	return models.CatalogStats{TotalTitles: 42, Crawler: cs, Embedder: es}, nil
}

func TestMCPFailClosedAndAuth(t *testing.T) {
	// Empty token fails closed with 503.
	hDisabled, err := NewHandler(Deps{SearchEngine: &fakeSearchEngine{}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	rec := httptest.NewRecorder()
	hDisabled.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when MCP_BEARER_TOKEN unset, got %d", rec.Code)
	}

	// Weak/placeholder token rejected at startup.
	if _, err := NewHandler(Deps{BearerToken: "short"}); err == nil {
		t.Fatal("expected short token rejected")
	}
	if _, err := NewHandler(Deps{BearerToken: "replace-with-random-token"}); err == nil {
		t.Fatal("expected placeholder token rejected")
	}

	// Missing/wrong Bearer rejected with 401.
	h, err := NewHandler(Deps{
		SearchEngine: &fakeSearchEngine{},
		BearerToken:  "valid-secret-mcp-token-9999",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec2.Code)
	}
}

func TestMCPProtocolAndAll5Tools(t *testing.T) {
	h, err := NewHandler(Deps{
		SearchEngine: &fakeSearchEngine{},
		BearerToken:  "valid-secret-mcp-token-9999",
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer valid-secret-mcp-token-9999")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// initialize
	rInit := call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if rInit.Code != http.StatusOK || !strings.Contains(rInit.Body.String(), ProtocolVersion) {
		t.Fatalf("unexpected initialize: %d %s", rInit.Code, rInit.Body.String())
	}

	// notifications/initialized -> 202
	rNotif := call(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rNotif.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for notification, got %d", rNotif.Code)
	}

	// tools/list -> 5 tools
	rList := call(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var listResp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rList.Body.Bytes(), &listResp); err != nil || len(listResp.Result.Tools) != 5 {
		t.Fatalf("expected 5 tools, got %d (%v)", len(listResp.Result.Tools), err)
	}

	// All 5 tool calls
	for _, tc := range []struct {
		name string
		args string
	}{
		{"search_titles", `{"text_query":"hollow"}`},
		{"find_similar_titles", `{"appid_or_title":367520}`},
		{"get_title_details", `{"appid":367520}`},
		{"get_catalog_stats", `{}`},
	} {
		rec := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + tc.name + `","arguments":` + tc.args + `}}`)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"isError":true`) {
			t.Fatalf("tool %s failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// inspect_title_visuals returns URL-only JSON text block (no proxied image binary block).
	rVis := call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"inspect_title_visuals","arguments":{"appid":367520,"max_images":2}}}`)
	var visResp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(rVis.Body.Bytes(), &visResp); err != nil {
		t.Fatal(err)
	}
	if len(visResp.Result.Content) != 1 || visResp.Result.Content[0].Type != "text" {
		t.Fatalf("expected 1 text block (URL-only), got %+v", visResp.Result.Content)
	}
	var visPayload struct {
		AppID          int64  `json:"appid"`
		Found          bool   `json:"found"`
		StoreURL       string `json:"store_url"`
		ImagesReturned int    `json:"images_returned"`
		Images         []struct {
			Index int    `json:"index"`
			Kind  string `json:"kind"`
			URL   string `json:"url"`
		} `json:"images"`
	}
	if err := json.Unmarshal([]byte(visResp.Result.Content[0].Text), &visPayload); err != nil {
		t.Fatal(err)
	}
	if !visPayload.Found || visPayload.AppID != 367520 ||
		visPayload.StoreURL != "https://store.steampowered.com/app/367520/" ||
		visPayload.ImagesReturned != 1 || len(visPayload.Images) != 1 ||
		visPayload.Images[0].URL != "https://shared.fastly.steamstatic.com/ss1.png" {
		t.Fatalf("unexpected inspect_title_visuals payload: %+v", visPayload)
	}

	// Invalid JSON-RPC object missing jsonrpc/method and without id returns -32600 (not 202).
	rInv := call(`{}`)
	if rInv.Code != http.StatusOK || !strings.Contains(rInv.Body.String(), "-32600") {
		t.Fatalf("expected -32600 for invalid JSON-RPC object without id, got %d %s", rInv.Code, rInv.Body.String())
	}

	// GET returns 405 with Allow: POST, DELETE.
	reqGet := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	reqGet.Header.Set("Authorization", "Bearer valid-secret-mcp-token-9999")
	rGet := httptest.NewRecorder()
	h.ServeHTTP(rGet, reqGet)
	if rGet.Code != http.StatusMethodNotAllowed || rGet.Header().Get("Allow") != "POST, DELETE" {
		t.Fatalf("expected 405 Allow: POST, DELETE, got %d %q", rGet.Code, rGet.Header().Get("Allow"))
	}
}

func TestMCPOAuth21AuthAndRFC9728Header(t *testing.T) {
	const metaURL = "https://steam.cubus.sh/.well-known/oauth-protected-resource"
	validTokens := map[string]bool{"oauth-valid-access-token": true}

	// OAuth 2.1 works even when static MCP_BEARER_TOKEN is empty.
	h, err := NewHandler(Deps{
		SearchEngine:        &fakeSearchEngine{},
		BearerToken:         "",
		ResourceMetadataURL: metaURL,
		OAuthVerifier: func(_ context.Context, rawToken string) (bool, error) {
			return validTokens[rawToken], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Missing token returns 401 with RFC 9728 WWW-Authenticate header.
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", recUnauth.Code)
	}
	wantHeader := `Bearer resource_metadata="https://steam.cubus.sh/.well-known/oauth-protected-resource", scope="steam:read"`
	if got := recUnauth.Header().Get("WWW-Authenticate"); got != wantHeader {
		t.Fatalf("unexpected WWW-Authenticate: got %q, want %q", got, wantHeader)
	}

	// Valid OAuth token succeeds.
	reqOK := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqOK.Header.Set("Authorization", "Bearer oauth-valid-access-token")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid OAuth token, got %d: %s", recOK.Code, recOK.Body.String())
	}

	// Revoked token returns 401 with RFC 9728 WWW-Authenticate.
	delete(validTokens, "oauth-valid-access-token")
	recRevoked := httptest.NewRecorder()
	h.ServeHTTP(recRevoked, reqOK)
	if recRevoked.Code != http.StatusUnauthorized || recRevoked.Header().Get("WWW-Authenticate") != wantHeader {
		t.Fatalf("expected 401 with RFC 9728 header after revocation, got %d %q", recRevoked.Code, recRevoked.Header().Get("WWW-Authenticate"))
	}

	// Static MCP_BEARER_TOKEN still works as secondary fallback alongside OAuth.
	hBoth, err := NewHandler(Deps{
		SearchEngine:        &fakeSearchEngine{},
		BearerToken:         "static-fallback-token-1234",
		ResourceMetadataURL: metaURL,
		OAuthVerifier: func(_ context.Context, _ string) (bool, error) {
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqStatic := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqStatic.Header.Set("Authorization", "Bearer static-fallback-token-1234")
	recStatic := httptest.NewRecorder()
	hBoth.ServeHTTP(recStatic, reqStatic)
	if recStatic.Code != http.StatusOK {
		t.Fatalf("expected 200 with static fallback token, got %d", recStatic.Code)
	}
}

type multiVisualEngine struct {
	fakeSearchEngine
	assets []models.VisualAsset
}

func (m *multiVisualEngine) GetTitleVisualURLs(_ context.Context, _ int64, maxImages int) ([]models.VisualAsset, error) {
	if maxImages < len(m.assets) {
		return m.assets[:maxImages], nil
	}
	return m.assets, nil
}

func TestInspectTitleVisualsURLOrderAndEmpty(t *testing.T) {
	assets := []models.VisualAsset{
		{Kind: "gif", URL: "https://shared.fastly.steamstatic.com/a.gif"},
		{Kind: "screenshot", URL: "https://shared.fastly.steamstatic.com/b.jpg"},
		{Kind: "header", URL: "https://shared.fastly.steamstatic.com/c.jpg"},
	}
	h, err := NewHandler(Deps{
		SearchEngine: &multiVisualEngine{assets: assets},
		BearerToken:  "valid-secret-mcp-token-9999",
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inspect_title_visuals","arguments":{"appid":730,"max_images":2}}}`,
	))
	req.Header.Set("Authorization", "Bearer valid-secret-mcp-token-9999")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Result.Content) != 1 || resp.Result.Content[0].Type != "text" {
		t.Fatalf("expected single text block, got %+v", resp.Result.Content)
	}
	var payload struct {
		Found          bool   `json:"found"`
		StoreURL       string `json:"store_url"`
		ImagesReturned int    `json:"images_returned"`
		Images         []struct {
			Index int    `json:"index"`
			Kind  string `json:"kind"`
			URL   string `json:"url"`
		} `json:"images"`
	}
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Found || payload.StoreURL != "https://store.steampowered.com/app/730/" || payload.ImagesReturned != 2 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	for i := 0; i < 2; i++ {
		if payload.Images[i].Index != i || payload.Images[i].Kind != assets[i].Kind || payload.Images[i].URL != assets[i].URL {
			t.Fatalf("mismatch at %d: got %+v want %+v", i, payload.Images[i], assets[i])
		}
	}

	// Empty assets returns found=false and store_url cleanly.
	hEmpty, err := NewHandler(Deps{
		SearchEngine: &multiVisualEngine{assets: nil},
		BearerToken:  "valid-secret-mcp-token-9999",
	})
	if err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inspect_title_visuals","arguments":{"appid":730}}}`,
	))
	req2.Header.Set("Authorization", "Bearer valid-secret-mcp-token-9999")
	rec2 := httptest.NewRecorder()
	hEmpty.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unexpected empty status: %d %s", rec2.Code, rec2.Body.String())
	}
	var resp2 struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil || len(resp2.Result.Content) != 1 {
		t.Fatalf("unexpected empty rpc response: %v %s", err, rec2.Body.String())
	}
	var emptyPayload struct {
		Found          bool   `json:"found"`
		StoreURL       string `json:"store_url"`
		ImagesReturned int    `json:"images_returned"`
	}
	if err := json.Unmarshal([]byte(resp2.Result.Content[0].Text), &emptyPayload); err != nil {
		t.Fatal(err)
	}
	if emptyPayload.Found || emptyPayload.ImagesReturned != 0 || emptyPayload.StoreURL != "https://store.steampowered.com/app/730/" {
		t.Fatalf("unexpected empty payload: %+v", emptyPayload)
	}
}

func TestMCPAnonymousModeAndGlobalCostLimiter(t *testing.T) {
	now := time.Now()
	lim := NewGlobalCostLimiter(2.0, 6, func() time.Time { return now })
	h, err := NewHandler(Deps{
		SearchEngine:   &fakeSearchEngine{},
		PublicBaseURL:  "https://steam.cubus.sh",
		AllowAnonymous: true,
		GlobalLimiter:  lim,
	})
	if err != nil {
		t.Fatal(err)
	}

	callFromIP := func(ip, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.RemoteAddr = ip + ":12345"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// initialize includes HTTPS serverInfo.icons + websiteUrl.
	rInit := callFromIP("198.51.100.1", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`)
	if rInit.Code != http.StatusOK || !strings.Contains(rInit.Body.String(), "https://steam.cubus.sh/static/icons/icon-128.png") {
		t.Fatalf("expected serverInfo.icons in initialize response, got %d %s", rInit.Code, rInit.Body.String())
	}
	now = now.Add(time.Second) // refill 2 tokens so bucket is full again (6)

	// Anonymous call succeeds without Authorization header; search_titles costs 5 -> 1 token left.
	r1 := callFromIP("198.51.100.1", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hollow"}}}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("expected 200 anonymous search_titles, got %d: %s", r1.Code, r1.Body.String())
	}

	// inspect_title_visuals costs 1 -> 0 tokens left (succeeds from different IP).
	r2 := callFromIP("203.0.113.9", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inspect_title_visuals","arguments":{"appid":367520}}}`)
	if r2.Code != http.StatusOK {
		t.Fatalf("expected 200 inspect_title_visuals, got %d: %s", r2.Code, r2.Body.String())
	}

	// Next call from yet another IP hits global limit (429 + Retry-After).
	r3 := callFromIP("192.0.2.50", `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if r3.Code != http.StatusTooManyRequests || r3.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d headers=%+v", r3.Code, r3.Header())
	}

	snap := h.HealthStatus()
	if !snap.AllowAnonymous || snap.RateLimit.TotalAllowed != 3 || snap.RateLimit.TotalRejected != 1 || snap.RateLimit.LoadState != "saturated" {
		t.Fatalf("unexpected health snapshot: %+v", snap)
	}

	// Advance clock by 2s -> refills 4 tokens (enough for find_similar_titles cost 2, not search_titles cost 5).
	now = now.Add(2 * time.Second)
	r4 := callFromIP("198.51.100.2", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hades"}}}`)
	if r4.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for cost-5 call with 4 tokens available, got %d", r4.Code)
	}
	r5 := callFromIP("198.51.100.3", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"find_similar_titles","arguments":{"appid_or_title":367520}}}`)
	if r5.Code != http.StatusOK {
		t.Fatalf("expected 200 for cost-2 call with 4 tokens available, got %d: %s", r5.Code, r5.Body.String())
	}

	// Batch request sums costs: [find_similar_titles(2), ping(1)] = cost 3 > remaining 2 -> 429 JSON-RPC error.
	rBatch := callFromIP("198.51.100.4", `[
		{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"find_similar_titles","arguments":{"appid_or_title":367520}}},
		{"jsonrpc":"2.0","id":7,"method":"ping"}
	]`)
	if rBatch.Code != http.StatusTooManyRequests || !strings.Contains(rBatch.Body.String(), `"code":-32029`) {
		t.Fatalf("expected 429 JSON-RPC -32029 for batch cost 3 with 2 tokens left, got %d %s", rBatch.Code, rBatch.Body.String())
	}

	// Batch whose total cost exceeds burst capacity (6) is rejected with 400 / -32600 instead of 429.
	rOverCap := callFromIP("198.51.100.5", `[
		{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"a"}}},
		{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"b"}}}
	]`)
	if rOverCap.Code != http.StatusBadRequest || !strings.Contains(rOverCap.Body.String(), `"code":-32600`) {
		t.Fatalf("expected 400 -32600 for batch cost > capacity, got %d %s", rOverCap.Code, rOverCap.Body.String())
	}
}

func TestMCPGetCatalogStatsRedaction(t *testing.T) {
	appID := int64(730)
	h, err := NewHandler(Deps{
		SearchEngine:   &fakeSearchEngine{},
		AllowAnonymous: true,
		GetCrawlerStatus: func() models.CrawlerStatus {
			return models.CrawlerStatus{
				Running:       true,
				Phase:         "details",
				CurrentAppID:  &appID,
				Total429Count: 15,
				LastError:     "secret-crawler-internal-error",
			}
		},
		GetEmbedderStatus: func() models.EmbedderStatus {
			return models.EmbedderStatus{
				Running:         true,
				GPUWorkerStatus: "http://gpu-internal:8080",
				LastError:       "secret-embedder-internal-error",
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_catalog_stats","arguments":{}}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, forbidden := range []string{
		"secret-crawler-internal-error",
		"secret-embedder-internal-error",
		"last_error",
		"storefront_delay_ms",
		"runtime_settings",
		"current_appid",
		"total_429_count",
		"error_titles",
		"gpu_worker_status",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("get_catalog_stats leaked %q: %s", forbidden, body)
		}
	}

	// Unknown field on get_catalog_stats is rejected.
	reqBad := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_catalog_stats","arguments":{"extra":true}}}`))
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusOK || !strings.Contains(recBad.Body.String(), `"isError":true`) {
		t.Fatalf("expected tool error for unknown field on get_catalog_stats, got %d %s", recBad.Code, recBad.Body.String())
	}
}

type deadlineCheckingEngine struct {
	fakeSearchEngine
	lastRemaining time.Duration
	searchCalls   atomic.Int32
}

func (e *deadlineCheckingEngine) SearchTitles(ctx context.Context, p search.SearchParams) (models.SearchResult, error) {
	e.searchCalls.Add(1)
	if dl, ok := ctx.Deadline(); ok {
		e.lastRemaining = time.Until(dl)
	}
	return e.fakeSearchEngine.SearchTitles(ctx, p)
}

func (e *deadlineCheckingEngine) GetTitleDetails(ctx context.Context, appid int64) (*models.TitleDetails, error) {
	if dl, ok := ctx.Deadline(); ok {
		e.lastRemaining = time.Until(dl)
	}
	return e.fakeSearchEngine.GetTitleDetails(ctx, appid)
}

type errBodyReader struct{}

func (errBodyReader) Read([]byte) (int, error) { return 0, errors.New("should not read body when saturated") }
func (errBodyReader) Close() error             { return nil }

func TestMCPHardeningDeadlinesAdmissionAndValidation(t *testing.T) {
	// 1. Per-tool deadlines (25s for search, 10s for lookup) and batch ctx.Err() check.
	eng := &deadlineCheckingEngine{}
	h, err := NewHandler(Deps{SearchEngine: eng, AllowAnonymous: true})
	if err != nil {
		t.Fatal(err)
	}

	recS := httptest.NewRecorder()
	h.ServeHTTP(recS, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hades"}}}`)))
	if recS.Code != http.StatusOK || eng.lastRemaining <= 0 || eng.lastRemaining > SearchToolTimeout+time.Second {
		t.Fatalf("expected search_titles deadline <= %v, got %v", SearchToolTimeout, eng.lastRemaining)
	}

	recD := httptest.NewRecorder()
	h.ServeHTTP(recD, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_title_details","arguments":{"appid":367520}}}`)))
	if recD.Code != http.StatusOK || eng.lastRemaining <= 0 || eng.lastRemaining > LookupToolTimeout+time.Second {
		t.Fatalf("expected get_title_details deadline <= %v, got %v", LookupToolTimeout, eng.lastRemaining)
	}

	// Pre-canceled batch context returns clean JSON-RPC error without executing tools.
	eng.searchCalls.Store(0)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	batchReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`[{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hades"}}}]`)).WithContext(canceledCtx)
	recBatch := httptest.NewRecorder()
	h.ServeHTTP(recBatch, batchReq)
	if recBatch.Code != http.StatusOK || !strings.Contains(recBatch.Body.String(), `"code":-32000`) || eng.searchCalls.Load() != 0 {
		t.Fatalf("expected canceled batch JSON-RPC -32000 with 0 tool calls, got %d calls=%d body=%s", recBatch.Code, eng.searchCalls.Load(), recBatch.Body.String())
	}

	// 2. Pre-read admission sheds saturated bursts BEFORE reading request body.
	now := time.Now()
	satLim := NewGlobalCostLimiter(1.0, 1, func() time.Time { return now })
	satLim.Allow(1) // drain to 0
	if satLim.PeekAvailable() != 0 {
		t.Fatalf("expected PeekAvailable=0, got %d", satLim.PeekAvailable())
	}
	hSat, _ := NewHandler(Deps{SearchEngine: eng, AllowAnonymous: true, GlobalLimiter: satLim})
	satReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	satReq.Body = errBodyReader{}
	recSat := httptest.NewRecorder()
	hSat.ServeHTTP(recSat, satReq)
	if recSat.Code != http.StatusTooManyRequests || !strings.Contains(recSat.Body.String(), `"code":-32029`) {
		t.Fatalf("expected pre-read 429 -32029 without reading body, got %d %s", recSat.Code, recSat.Body.String())
	}

	// 3. Per-IP unauth-failure limiter blocks bogus Bearer floods before calling OAuthVerifier.
	var verifyCalls atomic.Int32
	hAuth, err := NewHandler(Deps{
		SearchEngine:  eng,
		UnauthLimiter: auth.NewLimiter(2, 2),
		OAuthVerifier: func(context.Context, string) (bool, error) {
			verifyCalls.Add(1)
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		r.RemoteAddr = "198.51.100.77:5555"
		r.Header.Set("Authorization", "Bearer bogus-token")
		w := httptest.NewRecorder()
		hAuth.ServeHTTP(w, r)
		if i < 2 && w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i, w.Code)
		}
		if i >= 2 && w.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d expected 429 throttle, got %d", i, w.Code)
		}
	}
	if verifyCalls.Load() != 2 {
		t.Fatalf("expected OAuthVerifier called at most 2 times before throttling, got %d", verifyCalls.Load())
	}

	// 4. Input validation: channels enum/cap, NUL bytes, JSON decode sanitization, reflected name truncation.
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"invalid channel", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_similar_titles","arguments":{"appid_or_title":367520,"channels":["text","bogus"]}}}`, `"isError":true`},
		{"too many channels", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_similar_titles","arguments":{"appid_or_title":367520,"channels":["text","visual","audio","text"]}}}`, `"isError":true`},
		{"nul in text_query", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hello\u0000world"}}}`, `"isError":true`},
		{"nul in appid_or_title", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_similar_titles","arguments":{"appid_or_title":"Hollow\u0000Knight"}}}`, `"isError":true`},
		{"bad field type sanitized", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":12345}}}`, `malformed JSON or invalid field type`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body)))
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("case %s: expected %q in %s", tc.name, tc.want, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "Go struct field") {
			t.Fatalf("case %s leaked Go struct type in error: %s", tc.name, rec.Body.String())
		}
	}

	longName := strings.Repeat("x", 120)
	recLongM := httptest.NewRecorder()
	h.ServeHTTP(recLongM, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+longName+`"}`)))
	if strings.Contains(recLongM.Body.String(), strings.Repeat("x", 65)) {
		t.Fatalf("expected unknown method name truncated to 64 chars: %s", recLongM.Body.String())
	}
	recLongT := httptest.NewRecorder()
	h.ServeHTTP(recLongT, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+longName+`"}}`)))
	if strings.Contains(recLongT.Body.String(), strings.Repeat("x", 65)) {
		t.Fatalf("expected unknown tool name truncated to 64 chars: %s", recLongT.Body.String())
	}

	// 5. trimQuery fast-path and UTF-8 rune truncation.
	if got := trimQuery("  hollow knight  "); got != "hollow knight" {
		t.Fatalf("unexpected trimQuery fast-path: %q", got)
	}
	longKR := strings.Repeat("가", MaxQueryChars+25)
	if got := trimQuery(longKR); len([]rune(got)) != MaxQueryChars {
		t.Fatalf("expected %d runes from trimQuery, got %d", MaxQueryChars, len([]rune(got)))
	}
}

type blockingSearchEngine struct {
	fakeSearchEngine
	started chan struct{}
	release chan struct{}
}

func (b *blockingSearchEngine) SearchTitles(ctx context.Context, p search.SearchParams) (models.SearchResult, error) {
	b.started <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return models.SearchResult{}, ctx.Err()
	}
	return b.fakeSearchEngine.SearchTitles(ctx, p)
}

func TestMCPInFlightConcurrencyLimit(t *testing.T) {
	eng := &blockingSearchEngine{
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	h, err := NewHandler(Deps{
		SearchEngine:   eng,
		AllowAnonymous: true,
		MaxInFlight:    2,
	})
	if err != nil {
		t.Fatal(err)
	}

	searchBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hollow"}}}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(searchBody)))
			codes[idx] = rec.Code
		}(i)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-eng.started:
		case <-time.After(2 * time.Second):
			close(eng.release)
			t.Fatal("timed out waiting for in-flight requests to enter search engine")
		}
	}

	// 3rd concurrent request must fail fast with 503 before reading body.
	reqBusy := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	reqBusy.Body = errBodyReader{}
	recBusy := httptest.NewRecorder()
	h.ServeHTTP(recBusy, reqBusy)
	if recBusy.Code != http.StatusServiceUnavailable {
		close(eng.release)
		t.Fatalf("expected 503 when in-flight limit reached, got %d: %s", recBusy.Code, recBusy.Body.String())
	}
	if got := recBusy.Header().Get("Retry-After"); got != "1" {
		close(eng.release)
		t.Fatalf("expected Retry-After: 1, got %q", got)
	}
	if got := recBusy.Header().Get("Cache-Control"); got != "no-store" {
		close(eng.release)
		t.Fatalf("expected Cache-Control: no-store, got %q", got)
	}
	var busyResp rpcResponse
	if err := json.Unmarshal(recBusy.Body.Bytes(), &busyResp); err != nil {
		close(eng.release)
		t.Fatalf("expected JSON-RPC error envelope, decode failed: %v body=%s", err, recBusy.Body.String())
	}
	if busyResp.JSONRPC != "2.0" || string(busyResp.ID) != "null" || busyResp.Error == nil || busyResp.Error.Code != -32000 || !strings.Contains(busyResp.Error.Message, "server busy") {
		close(eng.release)
		t.Fatalf("unexpected JSON-RPC busy error: %+v raw=%s", busyResp, recBusy.Body.String())
	}

	// Release the 2 in-flight requests and verify subsequent requests succeed again.
	close(eng.release)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("in-flight request %d expected 200, got %d", i, code)
		}
	}

	recAfter := httptest.NewRecorder()
	h.ServeHTTP(recAfter, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)))
	if recAfter.Code != http.StatusOK {
		t.Fatalf("expected 200 after in-flight slots released, got %d: %s", recAfter.Code, recAfter.Body.String())
	}
}

func TestMCPMaintenancePauseDuringDailyBatch(t *testing.T) {
	maintenance := true
	h, err := NewHandler(Deps{
		SearchEngine:   &fakeSearchEngine{},
		AllowAnonymous: true,
		IsMaintenance:  func() bool { return maintenance },
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Body = errBodyReader{}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 during maintenance, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("expected Retry-After: 60, got %q", got)
	}
	var resp rpcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != -32000 || !strings.Contains(resp.Error.Message, "00:00 UTC") {
		t.Fatalf("unexpected maintenance error: %+v", resp)
	}

	maintenance = false
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 after maintenance ends, got %d: %s", recOK.Code, recOK.Body.String())
	}
}

func TestMCPModernProtocolNegotiationDiscoverToolsAndSkillsSEP2640(t *testing.T) {
	h, err := NewHandler(Deps{
		SearchEngine:   &fakeSearchEngine{},
		PublicBaseURL:  "https://steam.cubus.sh",
		AllowAnonymous: true,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	post := func(body string, protoHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		if protoHeader != "" {
			req.Header.Set("MCP-Protocol-Version", protoHeader)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Protocol version negotiation on initialize (2025-11-25, 2025-06-18, 2025-03-26, unknown -> default).
	for _, tc := range []struct {
		reqVer  string
		wantVer string
	}{
		{"2026-07-28", "2026-07-28"},
		{"2025-11-25", "2025-11-25"},
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"2099-01-01", ProtocolVersion},
	} {
		rec := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+tc.reqVer+`"}}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("initialize(%s) status=%d body=%s", tc.reqVer, rec.Code, rec.Body.String())
		}
		var out struct {
			Result struct {
				ProtocolVersion string         `json:"protocolVersion"`
				Capabilities    map[string]any `json:"capabilities"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Result.ProtocolVersion != tc.wantVer {
			t.Fatalf("initialize(%s) negotiated=%q want=%q", tc.reqVer, out.Result.ProtocolVersion, tc.wantVer)
		}
		exts, _ := out.Result.Capabilities["extensions"].(map[string]any)
		if exts[SkillsExtensionID] == nil || out.Result.Capabilities["resources"] == nil {
			t.Fatalf("initialize missing SEP-2640 skills/resources capabilities: %+v", out.Result.Capabilities)
		}
	}

	// 2. Stateless 2026-07-28 server/discover.
	recDisc := post(`{"jsonrpc":"2.0","id":"d1","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, "2026-07-28")
	if recDisc.Code != http.StatusOK || recDisc.Header().Get("MCP-Protocol-Version") != "2026-07-28" {
		t.Fatalf("server/discover status=%d hdr=%q body=%s", recDisc.Code, recDisc.Header().Get("MCP-Protocol-Version"), recDisc.Body.String())
	}
	var discOut struct {
		Result struct {
			ResultType      string `json:"resultType"`
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recDisc.Body.Bytes(), &discOut); err != nil {
		t.Fatal(err)
	}
	if discOut.Result.ResultType != "complete" || discOut.Result.ProtocolVersion != "2026-07-28" {
		t.Fatalf("unexpected server/discover result: %+v", discOut.Result)
	}

	// 3. Invalid MCP-Protocol-Version header rejected; batching rejected on >= 2025-06-18.
	if recBadHdr := post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "1999-01-01"); recBadHdr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported MCP-Protocol-Version header, got %d", recBadHdr.Code)
	}
	if recBatchNew := post(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "2025-11-25"); recBatchNew.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for JSON-RPC batch under 2025-11-25, got %d", recBatchNew.Code)
	}
	if recBatchLegacy := post(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "2025-03-26"); recBatchLegacy.Code != http.StatusOK {
		t.Fatalf("expected 200 for JSON-RPC batch under legacy 2025-03-26, got %d", recBatchLegacy.Code)
	}

	// 4. tools/list has readOnlyHint annotations, title, outputSchema, and oneOf on appid_or_title.
	recTools := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "2025-11-25")
	if recTools.Code != http.StatusOK {
		t.Fatalf("tools/list failed: %d", recTools.Code)
	}
	var toolsOut struct {
		Result struct {
			Tools []ToolDescriptor `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recTools.Body.Bytes(), &toolsOut); err != nil {
		t.Fatal(err)
	}
	if len(toolsOut.Result.Tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(toolsOut.Result.Tools))
	}
	for _, tool := range toolsOut.Result.Tools {
		if tool.Title == "" || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint || !tool.Annotations.IdempotentHint {
			t.Fatalf("tool %q missing read-only annotations/title: %+v", tool.Name, tool)
		}
		if tool.OutputSchema == nil || tool.OutputSchema["type"] != "object" {
			t.Fatalf("tool %q missing object outputSchema: %+v", tool.Name, tool.OutputSchema)
		}
		if tool.Name == "find_similar_titles" {
			props, _ := tool.InputSchema["properties"].(map[string]any)
			aot, _ := props["appid_or_title"].(map[string]any)
			oneOf, _ := aot["oneOf"].([]any)
			if len(oneOf) != 2 {
				t.Fatalf("find_similar_titles.appid_or_title missing oneOf: %+v", aot)
			}
		}
	}

	// 5. tools/call returns both content text and structuredContent.
	recCall := post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_titles","arguments":{"text_query":"hollow"}}}`, "2025-11-25")
	if recCall.Code != http.StatusOK {
		t.Fatalf("tools/call failed: %d %s", recCall.Code, recCall.Body.String())
	}
	var callOut struct {
		Result struct {
			Content           []contentBlock `json:"content"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recCall.Body.Bytes(), &callOut); err != nil {
		t.Fatal(err)
	}
	if len(callOut.Result.Content) != 1 || callOut.Result.StructuredContent == nil || callOut.Result.StructuredContent["total"] != float64(1) {
		t.Fatalf("expected both content and structuredContent, got %+v", callOut.Result)
	}

	// 6. SEP-2640 skills/list, skills/get, resources/list, and resources/read with SHA-256 digest verification.
	recSkills := post(`{"jsonrpc":"2.0","id":4,"method":"skills/list"}`, "2026-07-28")
	if recSkills.Code != http.StatusOK {
		t.Fatalf("skills/list failed: %d %s", recSkills.Code, recSkills.Body.String())
	}
	var skillsOut struct {
		Result struct {
			Skills     []SkillEntry `json:"skills"`
			TTLMs      int          `json:"ttlMs"`
			CacheScope string       `json:"cacheScope"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recSkills.Body.Bytes(), &skillsOut); err != nil {
		t.Fatal(err)
	}
	if len(skillsOut.Result.Skills) != 1 || skillsOut.Result.TTLMs <= 0 || skillsOut.Result.CacheScope != "public" {
		t.Fatalf("unexpected skills/list result: %+v", skillsOut.Result)
	}
	sk := skillsOut.Result.Skills[0]
	if sk.URI != "skill://steamcp-discovery/SKILL.md" || sk.Frontmatter["name"] != "steamcp-discovery" || len(sk.Resources) != 3 {
		t.Fatalf("unexpected skill entry: %+v", sk)
	}

	recGet := post(`{"jsonrpc":"2.0","id":5,"method":"skills/get","params":{"uri":"skill://steamcp-discovery/SKILL.md"}}`, "2026-07-28")
	if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), `"steamcp-discovery"`) {
		t.Fatalf("skills/get failed: %d %s", recGet.Code, recGet.Body.String())
	}
	recGetMissing := post(`{"jsonrpc":"2.0","id":6,"method":"skills/get","params":{"uri":"skill://unknown/SKILL.md"}}`, "2026-07-28")
	if recGetMissing.Code != http.StatusOK || !strings.Contains(recGetMissing.Body.String(), `"-32602"`) && !strings.Contains(recGetMissing.Body.String(), `-32602`) {
		t.Fatalf("skills/get missing expected -32602, got %d %s", recGetMissing.Code, recGetMissing.Body.String())
	}

	recResList := post(`{"jsonrpc":"2.0","id":7,"method":"resources/list"}`, "2026-07-28")
	if recResList.Code != http.StatusOK || !strings.Contains(recResList.Body.String(), "skill://steamcp-discovery/SKILL.md") {
		t.Fatalf("resources/list failed: %d %s", recResList.Code, recResList.Body.String())
	}

	// Verify every file listed in skills/list manifest passes size + SHA-256 verification via resources/read.
	for _, mf := range sk.Resources {
		recRead := post(`{"jsonrpc":"2.0","id":8,"method":"resources/read","params":{"uri":"`+mf.URI+`"}}`, "2026-07-28")
		if recRead.Code != http.StatusOK {
			t.Fatalf("resources/read(%s) failed: %d %s", mf.URI, recRead.Code, recRead.Body.String())
		}
		var readOut struct {
			Result struct {
				Contents []struct {
					URI      string `json:"uri"`
					MimeType string `json:"mimeType"`
					Text     string `json:"text"`
				} `json:"contents"`
			} `json:"result"`
		}
		if err := json.Unmarshal(recRead.Body.Bytes(), &readOut); err != nil {
			t.Fatal(err)
		}
		if len(readOut.Result.Contents) != 1 {
			t.Fatalf("resources/read(%s) expected 1 content block, got %d", mf.URI, len(readOut.Result.Contents))
		}
		got := readOut.Result.Contents[0]
		if got.URI != mf.URI || got.MimeType != markdownMimeType || len(got.Text) != mf.Size {
			t.Fatalf("resources/read(%s) metadata/size mismatch: got len=%d want=%d", mf.URI, len(got.Text), mf.Size)
		}
		sum := sha256.Sum256([]byte(got.Text))
		wantDigest := "sha256:" + hex.EncodeToString(sum[:])
		if wantDigest != mf.Digest {
			t.Fatalf("resources/read(%s) digest mismatch: got=%s manifest=%s", mf.URI, wantDigest, mf.Digest)
		}
	}

	recReadMissing := post(`{"jsonrpc":"2.0","id":9,"method":"resources/read","params":{"uri":"skill://steamcp-discovery/nope.md"}}`, "2026-07-28")
	if recReadMissing.Code != http.StatusOK || !strings.Contains(recReadMissing.Body.String(), `-32002`) {
		t.Fatalf("resources/read missing expected -32002, got %d %s", recReadMissing.Code, recReadMissing.Body.String())
	}
}
