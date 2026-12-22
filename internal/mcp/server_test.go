package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
