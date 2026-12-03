package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	h := NewHandler(Deps{
		DB:                fakePinger{ok: true},
		SearchEngine:      fakeEngine{},
		TrustProxyHeaders: true,
		GetCrawlerStatus:  func() models.CrawlerStatus { return models.CrawlerStatus{Phase: "idle", LastError: "secret internal err"} },
		GetEmbedderStatus: func() models.EmbedderStatus { return models.EmbedderStatus{LastError: "secret embed err"} },
	})

	// Embedded index.html and static assets carry strict CSP.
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
	}

	// /healthz returns 200 ok.
	recH := httptest.NewRecorder()
	reqH := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqH.RemoteAddr = "127.0.0.1:12345"
	h.ServeHTTP(recH, reqH)
	if recH.Code != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", recH.Code)
	}

	// /api/v1/stats redacts crawler/embedder last_error.
	recS := httptest.NewRecorder()
	h.ServeHTTP(recS, httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil))
	if recS.Code != http.StatusOK {
		t.Fatalf("expected 200 /api/v1/stats, got %d", recS.Code)
	}
	if strings.Contains(recS.Body.String(), "secret") {
		t.Fatalf("internal error leaked on public /api/v1/stats: %s", recS.Body.String())
	}

	// POST /api/v1/search rejects unknown fields and accepts valid JSON.
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/v1/search", strings.NewReader(`{"unknown":1}`)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d", recBad.Code)
	}

	recGood := httptest.NewRecorder()
	h.ServeHTTP(recGood, httptest.NewRequest(http.MethodPost, "/api/v1/search", strings.NewReader(`{"text_query":"hollow","limit":10}`)))
	if recGood.Code != http.StatusOK {
		t.Fatalf("expected 200 search, got %d (%s)", recGood.Code, recGood.Body.String())
	}
	var sr models.SearchResult
	if err := json.Unmarshal(recGood.Body.Bytes(), &sr); err != nil || sr.Limit != 10 {
		t.Fatalf("unexpected search response: %v %+v", err, sr)
	}

	// GET /api/v1/titles/404 -> 404; /api/v1/titles/10/similar -> 200.
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/v1/titles/404", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec404.Code)
	}
	recSim := httptest.NewRecorder()
	h.ServeHTTP(recSim, httptest.NewRequest(http.MethodGet, "/api/v1/titles/10/similar?limit=5", nil))
	if recSim.Code != http.StatusOK {
		t.Fatalf("expected 200 similar, got %d", recSim.Code)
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

	// Trusted proxy honors rightmost XFF, untrusted peer ignores XFF.
	reqProxy := httptest.NewRequest(http.MethodGet, "/", nil)
	reqProxy.RemoteAddr = "172.18.0.2:1234"
	reqProxy.Header.Set("X-Forwarded-For", "9.9.9.9, 8.8.8.8")
	if ip := ExtractClientIP(reqProxy, true); ip != "8.8.8.8" {
		t.Fatalf("expected rightmost XFF 8.8.8.8, got %q", ip)
	}

	reqDirect := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDirect.RemoteAddr = "203.0.113.10:1234"
	reqDirect.Header.Set("X-Forwarded-For", "1.2.3.4")
	if ip := ExtractClientIP(reqDirect, true); ip != "203.0.113.10" {
		t.Fatalf("untrusted peer must ignore XFF, got %q", ip)
	}
}
