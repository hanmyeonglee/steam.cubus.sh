package crawler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/models"
)

func TestParsers(t *testing.T) {
	if got := StripHTML("<p>Hello <b>Steam</b> &amp; World</p>"); got != "Hello Steam & World" {
		t.Fatalf("StripHTML mismatch: %q", got)
	}

	gifs := ExtractInlineGIFURLs(`
		<img src="https://shared.fastly.steamstatic.com/a.gif">
		<img src="http://127.0.0.1/evil.gif">
		<video poster="http://cdn.akamai.steamstatic.com/b.webm#x"></video>
	`)
	if len(gifs) != 2 || gifs[0] != "https://shared.fastly.steamstatic.com/a.gif" || gifs[1] != "https://cdn.akamai.steamstatic.com/b.webm" {
		t.Fatalf("unexpected inline GIFs: %v", gifs)
	}

	clean, ui, sub, audio := ParseSupportedLanguages("English<strong>*</strong>, Korean<strong>*</strong><br><em>*languages with full audio support</em>")
	if !ui || !sub || !audio || !strings.Contains(clean, "Korean") {
		t.Fatalf("unexpected korean audio parse: clean=%q ui=%v sub=%v audio=%v", clean, ui, sub, audio)
	}
	_, ui2, sub2, audio2 := ParseSupportedLanguages("English, Korean")
	if !ui2 || !sub2 || audio2 {
		t.Fatalf("expected Korean UI+sub without audio: ui=%v sub=%v audio=%v", ui2, sub2, audio2)
	}

	d1 := ParseReleaseDate("2024년 5월 12일", false)
	if d1 == nil || d1.Format("2006-01-02") != "2024-05-12" {
		t.Fatalf("unexpected KO date: %v", d1)
	}
	d2 := ParseReleaseDate("24 Feb, 2017", false)
	if d2 == nil || d2.Format("2006-01-02") != "2017-02-24" {
		t.Fatalf("unexpected EN date: %v", d2)
	}
	if ParseReleaseDate("24 Feb, 2017", true) != nil {
		t.Fatal("comingSoon should produce nil release date")
	}

	med := ComputeMedianPlaytime([]map[string]any{
		{"author": map[string]any{"playtime_forever": 60}},
		{"author": map[string]any{"playtime_forever": 180}},
		{"author": map[string]any{"playtime_forever": 600}},
	})
	if med == nil || *med != 180 {
		t.Fatalf("expected median 180, got %v", med)
	}

	cat, details := ParseDeckCompatibility(map[string]any{
		"results": map[string]any{"resolved_category": 3, "resolved_items": []any{"ok"}},
	})
	if cat != "verified" || details["resolved_category"] != 3 {
		t.Fatalf("unexpected deck parse: %q %v", cat, details)
	}
}

func TestSteamClientRedactionAnd429Retry(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var recorded429 atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/IStoreService/GetAppList/v1/":
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"apps":              []any{map[string]any{"appid": 100, "name": "Hollow Knight", "last_modified": 1700000000}},
					"have_more_results": false,
					"last_appid":        100,
				},
			})
		case "/api/appdetails":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.SteamWebAPIKey = "SECRET_STEAM_KEY_XYZ"
	noSleep := func(context.Context, time.Duration) error { return nil }
	client := NewSteamClient(
		cfg,
		func(context.Context, time.Time) error {
			recorded429.Add(1)
			return nil
		},
		WithSteamHTTPClient(srv.Client()),
		WithSteamBases(srv.URL, srv.URL),
		WithSteamSleepFn(noSleep),
		WithSteamLimiters(
			NewTokenBucketLimiter(10, nil, noSleep),
			NewTokenBucketLimiter(10, nil, noSleep),
			NewBackoffTracker(time.Millisecond, time.Second, func(time.Duration) time.Duration { return 0 }),
		),
	)

	apps, haveMore, lastID, err := client.GetAppList(ctx, nil, 0, 50)
	if err != nil {
		t.Fatalf("GetAppList failed: %v", err)
	}
	if len(apps) != 1 || haveMore || lastID != 100 || recorded429.Load() != 1 {
		t.Fatalf("unexpected GetAppList result: len=%d more=%v last=%d 429s=%d", len(apps), haveMore, lastID, recorded429.Load())
	}

	// Verify API key redaction helper and huge Retry-After clamp.
	redacted := RedactAPIKey("GET https://api.steampowered.com/foo?key=SECRET_STEAM_KEY_XYZ&x=1", "SECRET_STEAM_KEY_XYZ")
	if strings.Contains(redacted, "SECRET_STEAM_KEY_XYZ") {
		t.Fatalf("API key leaked in redacted string: %q", redacted)
	}
	bt := NewBackoffTracker(time.Second, 300*time.Second, nil)
	if got := bt.ParseRetryAfter("1e12"); got != 300*time.Second {
		t.Fatalf("expected huge Retry-After clamped to 300s, got %v", got)
	}
}

type fakeCrawlerStore struct {
	rt         models.RuntimeSettings
	meta       map[string]string
	tags       []TagUpsert
	appList    []AppListEntry
	pending    []int64
	savedBasic int
	enrichNext int64
	enriched   []EnrichPayload
}

func (f *fakeCrawlerStore) GetRuntimeSettings(context.Context) (models.RuntimeSettings, error) {
	return f.rt, nil
}
func (f *fakeCrawlerStore) GetMetadata(_ context.Context, k string) (string, bool, error) {
	v, ok := f.meta[k]
	return v, ok, nil
}
func (f *fakeCrawlerStore) SetMetadata(_ context.Context, k, v string) error {
	f.meta[k] = v
	return nil
}
func (f *fakeCrawlerStore) UpsertTags(_ context.Context, tags []TagUpsert) error {
	f.tags = append(f.tags, tags...)
	return nil
}
func (f *fakeCrawlerStore) UpsertAppListPage(_ context.Context, entries []AppListEntry) error {
	f.appList = append(f.appList, entries...)
	return nil
}
func (f *fakeCrawlerStore) ListPendingBasicAppIDs(_ context.Context, _ int) ([]int64, error) {
	out := f.pending
	f.pending = nil
	return out, nil
}
func (f *fakeCrawlerStore) SaveBasicBrowseBatch(_ context.Context, req []int64, _ []BasicBrowseUpdate) error {
	f.savedBasic += len(req)
	return nil
}
func (f *fakeCrawlerStore) NextTitleToEnrich(_ context.Context, refreshMode bool) (int64, bool, error) {
	if !refreshMode && f.enrichNext > 0 {
		id := f.enrichNext
		f.enrichNext = 0
		return id, true, nil
	}
	return 0, false, nil
}
func (f *fakeCrawlerStore) SaveEnrichedTitle(_ context.Context, p EnrichPayload) error {
	f.enriched = append(f.enriched, p)
	return nil
}
func (f *fakeCrawlerStore) RecordTitleError(context.Context, int64, string) error { return nil }

func TestWorkerPhasesEndToEnd(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/IStoreService/GetTagList/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{"tags": []any{map[string]any{"tagid": 19, "name": "Action"}}},
			})
		case "/IStoreService/GetAppList/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"apps":              []any{map[string]any{"appid": 367520, "name": "Hollow Knight"}},
					"have_more_results": false,
					"last_appid":        367520,
				},
			})
		case "/IStoreBrowseService/GetItems/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"store_items": []any{map[string]any{"appid": 367520, "name": "Hollow Knight", "is_free": false}},
				},
			})
		case "/api/appdetails":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"367520": map[string]any{
					"success": true,
					"data": map[string]any{
						"name":                "Hollow Knight",
						"short_description":   "Forge your own path",
						"supported_languages": "English, Korean",
						"demos":               []any{map[string]any{"appid": 999999, "description": "Demo"}},
					},
				},
			})
		case "/IUserReviewsService/GetAppReviews/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"query_summary": map[string]any{"total_reviews": 100, "total_positive": 97, "review_score_desc": "Overwhelmingly Positive"},
					"reviews": []any{
						map[string]any{"recommendationid": "r1", "language": "english", "voted_up": true, "review": "Masterpiece", "author": map[string]any{"playtime_forever": 900}},
					},
				},
			})
		case "/saleaction/ajaxgetdeckappcompatibilityreport":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{"resolved_category": 3}})
		case "/IStoreQueryService/MoreLikeThis/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"ids": []any{map[string]any{"appid": 1030300}}}})
		case "/ISteamUserStats/GetSchemaForGame/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{"game": map[string]any{"availableGameStats": map[string]any{"achievements": []any{map[string]any{"name": "ACH_1", "displayName": "First"}}}}})
		case "/ISteamUserStats/GetGlobalAchievementPercentagesForApp/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{"achievementpercentages": map[string]any{"achievements": []any{map[string]any{"name": "ACH_1", "percent": 42.5}}}})
		case "/ISteamNews/GetNewsForApp/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{"appnews": map[string]any{"newsitems": []any{map[string]any{"gid": "g1", "title": "Patch 1.5", "contents": "<b>Fixed</b>", "date": 1700000000}}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.SteamWebAPIKey = "TEST_API_KEY"
	noSleep := func(context.Context, time.Duration) error { return nil }
	steam := NewSteamClient(cfg, nil,
		WithSteamHTTPClient(srv.Client()),
		WithSteamBases(srv.URL, srv.URL),
		WithSteamSleepFn(noSleep),
		WithSteamLimiters(
			NewTokenBucketLimiter(10, nil, noSleep),
			NewTokenBucketLimiter(10, nil, noSleep),
			NewBackoffTracker(time.Millisecond, time.Second, func(time.Duration) time.Duration { return 0 }),
		),
	)

	store := &fakeCrawlerStore{
		rt:         models.RuntimeSettings{CrawlerEnabled: true, StorefrontDelayMS: 1},
		meta:       map[string]string{},
		pending:    []int64{367520},
		enrichNext: 367520,
	}
	worker := NewWorker(store, steam, cfg)

	// 1. Tags -> 2. AppList -> 3. Basic batch -> 4. Enrich -> 5. Idle.
	for i := range 4 {
		did, err := worker.RunOnce(ctx)
		if err != nil || !did {
			t.Fatalf("step %d failed: did=%v err=%v", i+1, did, err)
		}
	}
	if len(store.tags) != 1 || len(store.appList) != 1 || store.savedBasic != 1 || len(store.enriched) != 1 {
		t.Fatalf("unexpected worker progress: tags=%d apps=%d basic=%d enriched=%d", len(store.tags), len(store.appList), store.savedBasic, len(store.enriched))
	}
	ep := store.enriched[0]
	if ep.DeckCategory != "verified" || len(ep.RelatedApps) != 1 || len(ep.SimilarAppIDs) != 1 || len(ep.Achievements) != 1 || len(ep.PatchNotes) != 1 {
		t.Fatalf("incomplete enrichment payload: %+v", ep)
	}
}
