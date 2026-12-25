package crawler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	rt          models.RuntimeSettings
	meta        map[string]string
	setMetaErr  error
	tags        []TagUpsert
	appList     []AppListEntry
	pending     []int64
	savedBasic  int
	enrichNext  int64
	enriched    []EnrichPayload
	recordedErr []int64
}

func (f *fakeCrawlerStore) GetRuntimeSettings(context.Context) (models.RuntimeSettings, error) {
	return f.rt, nil
}
func (f *fakeCrawlerStore) GetMetadata(_ context.Context, k string) (string, bool, error) {
	v, ok := f.meta[k]
	return v, ok, nil
}
func (f *fakeCrawlerStore) SetMetadata(_ context.Context, k, v string) error {
	if f.setMetaErr != nil {
		return f.setMetaErr
	}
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
func (f *fakeCrawlerStore) RecordTitleError(_ context.Context, appid int64, _ string) error {
	f.recordedErr = append(f.recordedErr, appid)
	return nil
}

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

func TestParsersHardeningStripHTMLToStringDateClampAndCaps(t *testing.T) {
	// StripHTML must strip tags BEFORE html.UnescapeString so escaped brackets survive.
	if got := StripHTML("<p>Press &lt;space&gt; to <b>jump</b> &amp; dodge</p>"); got != "Press <space> to jump & dodge" {
		t.Fatalf("StripHTML order bug: got %q", got)
	}

	// toString must reject maps and slices.
	if got := toString(map[string]any{"a": 1}); got != "" {
		t.Fatalf("expected empty string for map, got %q", got)
	}
	if got := toString([]any{"a", "b"}); got != "" {
		t.Fatalf("expected empty string for slice, got %q", got)
	}
	if got := toString(42); got != "42" {
		t.Fatalf("expected scalar int converted, got %q", got)
	}

	// ParseReleaseDate clamps years to [1970, 2100].
	if d := ParseReleaseDate("1800년 1월 1일", false); d != nil {
		t.Fatalf("expected pre-1970 KO date rejected, got %v", d)
	}
	if d := ParseReleaseDate("2150년 1월 1일", false); d != nil {
		t.Fatalf("expected post-2100 KO date rejected, got %v", d)
	}
	if d := ParseReleaseDate("1 Jan, 1965", false); d != nil {
		t.Fatalf("expected pre-1970 EN date rejected, got %v", d)
	}
	if d := ParseReleaseDate("2200-01-01", false); d != nil {
		t.Fatalf("expected post-2100 EN date rejected, got %v", d)
	}
	if d := ParseReleaseDate(int64(99999999999), false); d != nil {
		t.Fatalf("expected post-2100 unix date rejected, got %v", d)
	}
	if d := ParseReleaseDate(map[string]any{"bad": true}, false); d != nil {
		t.Fatalf("expected map release date rejected, got %v", d)
	}

	// RelatedApps cap (100).
	dlcs := make([]any, 150)
	for i := range dlcs {
		dlcs[i] = float64(1000 + i)
	}
	_, related := ParseAppDetails(10, map[string]any{"name": "Game", "dlc": dlcs}, nil)
	if len(related) != MaxRelatedApps {
		t.Fatalf("expected RelatedApps capped at %d, got %d", MaxRelatedApps, len(related))
	}
}

func TestSplitBackoffTrackersAndResponseCaps(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/appdetails":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/IStoreService/GetTagList/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"tags": []any{}}})
		case "/saleaction/ajaxgetdeckappcompatibilityreport":
			// > 4 MiB response must be rejected on default endpoints.
			_, _ = w.Write([]byte(`{"pad":"`))
			_, _ = w.Write(bytes.Repeat([]byte("a"), defaultMaxSteamResponseBytes+100))
			_, _ = w.Write([]byte(`"}`))
		case "/IStoreService/GetAppList/v1/":
			// > 4 MiB response is allowed on GetAppList (32 MiB cap).
			_, _ = w.Write([]byte(`{"response":{"apps":[],"have_more_results":false,"last_appid":0,"pad":"`))
			_, _ = w.Write(bytes.Repeat([]byte("a"), defaultMaxSteamResponseBytes+100))
			_, _ = w.Write([]byte(`"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.SteamWebAPIKey = "KEY"
	noSleep := func(context.Context, time.Duration) error { return nil }
	sfBackoff := NewBackoffTracker(time.Second, 60*time.Second, func(time.Duration) time.Duration { return 0 })
	apiBackoff := NewBackoffTracker(time.Second, 60*time.Second, func(time.Duration) time.Duration { return 0 })
	client := NewSteamClient(cfg, nil,
		WithSteamHTTPClient(srv.Client()),
		WithSteamBases(srv.URL, srv.URL),
		WithSteamSleepFn(noSleep),
		WithSteamMaxRetries(1),
		WithSteamLimiters(NewTokenBucketLimiter(1, nil, noSleep), NewTokenBucketLimiter(1, nil, noSleep), nil),
		WithSteamBackoffs(sfBackoff, apiBackoff),
	)

	// Storefront 429 increments StorefrontBackoff.consecutive429.
	if _, err := client.GetAppDetails(ctx, 1, "english", "us"); !errors.Is(err, ErrSteamRateLimit) {
		t.Fatalf("expected ErrSteamRateLimit, got %v", err)
	}
	// API 200 OK must NOT reset StorefrontBackoff.
	if _, err := client.GetTagList(ctx, "english"); err != nil {
		t.Fatalf("GetTagList failed: %v", err)
	}
	sfBackoff.mu.Lock()
	consec := sfBackoff.consecutive429
	sfBackoff.mu.Unlock()
	if consec != 1 {
		t.Fatalf("expected StorefrontBackoff.consecutive429 == 1 after API 200 OK, got %d", consec)
	}

	// Default 4 MiB cap rejects oversized storefront payload.
	if _, err := client.GetDeckCompatibility(ctx, 1); !errors.Is(err, ErrSteamAPI) {
		t.Fatalf("expected default 4 MiB cap error, got %v", err)
	}
	// GetAppList 32 MiB cap accepts > 4 MiB payload.
	if _, _, _, err := client.GetAppList(ctx, nil, 0, 50); err != nil {
		t.Fatalf("expected GetAppList to accept >4 MiB payload, got %v", err)
	}
}

type crawlerCountRC struct {
	r    io.Reader
	read int64
}

func (c *crawlerCountRC) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}
func (c *crawlerCountRC) Close() error { return nil }

type crawlerRT func(*http.Request) (*http.Response, error)

func (f crawlerRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCrawlerTransientErrorNoPoisonCursorGuardAndCaps(t *testing.T) {
	// 1. Non-200 drain capped at 64 KiB.
	rc := &crawlerCountRC{r: bytes.NewReader(bytes.Repeat([]byte("Z"), 256*1024))}
	cfg := config.Default()
	cfg.SteamWebAPIKey = "KEY"
	noSleep := func(context.Context, time.Duration) error { return nil }
	drainClient := NewSteamClient(cfg, nil,
		WithSteamHTTPClient(&http.Client{
			Transport: crawlerRT(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: rc}, nil
			}),
		}),
		WithSteamSleepFn(noSleep),
		WithSteamMaxRetries(1),
		WithSteamLimiters(NewTokenBucketLimiter(1, nil, noSleep), NewTokenBucketLimiter(1, nil, noSleep), nil),
	)
	if _, err := drainClient.GetStoreBrowseItems(context.Background(), []int64{1, 2}, "US", "english"); !errors.Is(err, ErrSteamTransient) {
		t.Fatalf("expected ErrSteamTransient on 500, got %v", err)
	}
	if rc.read != maxSteamErrorBodyBytes {
		t.Fatalf("expected non-200 drain capped at %d bytes, got %d", maxSteamErrorBodyBytes, rc.read)
	}

	// 2. syncBasicBatch on transient 5xx must return (0, err) without poisoning all 50 appids.
	store500 := &fakeCrawlerStore{
		rt:      models.RuntimeSettings{CrawlerEnabled: true, StorefrontDelayMS: 1},
		meta:    map[string]string{"last_tag_sync_at": time.Now().UTC().Format(time.RFC3339Nano), "last_app_list_sync_at": time.Now().UTC().Format(time.RFC3339Nano)},
		pending: []int64{1, 2, 3, 4, 5},
	}
	w500 := NewWorker(store500, drainClient, cfg)
	if n, err := w500.syncBasicBatch(context.Background()); !errors.Is(err, ErrSteamTransient) || n != 0 {
		t.Fatalf("expected (0, ErrSteamTransient), got n=%d err=%v", n, err)
	}
	if len(store500.recordedErr) != 0 {
		t.Fatalf("transient 5xx must not poison appids via RecordTitleError, recorded=%v", store500.recordedErr)
	}

	// 3. maybeSyncAppList guards haveMore && nextLast <= lastAppID and checks SetMetadata errors.
	srvStuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"response": map[string]any{
				"apps":              []any{map[string]any{"appid": 100, "name": "Game"}},
				"have_more_results": true,
				"last_appid":        100,
			},
		})
	}))
	defer srvStuck.Close()

	stuckClient := NewSteamClient(cfg, nil,
		WithSteamHTTPClient(srvStuck.Client()),
		WithSteamBases(srvStuck.URL, srvStuck.URL),
		WithSteamSleepFn(noSleep),
		WithSteamLimiters(NewTokenBucketLimiter(1, nil, noSleep), NewTokenBucketLimiter(1, nil, noSleep), nil),
	)
	stuckStore := &fakeCrawlerStore{
		rt:   models.RuntimeSettings{CrawlerEnabled: true},
		meta: map[string]string{"app_list_last_appid": "100"},
	}
	wStuck := NewWorker(stuckStore, stuckClient, cfg)
	if _, err := wStuck.maybeSyncAppList(context.Background()); err == nil {
		t.Fatal("expected error when haveMore=true and nextLast <= lastAppID")
	}
	if stuckStore.meta["app_list_last_appid"] != "100" {
		t.Fatalf("stuck cursor should not be cleared, got %q", stuckStore.meta["app_list_last_appid"])
	}

	metaErrStore := &fakeCrawlerStore{
		rt:         models.RuntimeSettings{CrawlerEnabled: true},
		meta:       map[string]string{},
		setMetaErr: errors.New("db write error"),
	}
	wMetaErr := NewWorker(metaErrStore, stuckClient, cfg)
	if _, err := wMetaErr.maybeSyncAppList(context.Background()); err == nil {
		t.Fatal("expected SetMetadata error to propagate")
	}

	// 4. EnrichTitle caps Reviews (100) and Achievements (500) and aborts on ctx cancellation.
	bigRevs := make([]any, 130)
	for i := range bigRevs {
		bigRevs[i] = map[string]any{"recommendationid": fmt.Sprintf("r-%d", i), "language": "english", "review": "ok"}
	}
	bigAch := make([]any, 600)
	for i := range bigAch {
		bigAch[i] = map[string]any{"name": fmt.Sprintf("ACH_%d", i), "displayName": "A"}
	}
	srvBig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/appdetails":
			_ = json.NewEncoder(w).Encode(map[string]any{"10": map[string]any{"success": true, "data": map[string]any{"name": "Big"}}})
		case "/IUserReviewsService/GetAppReviews/v1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"query_summary": map[string]any{}, "reviews": bigRevs}})
		case "/ISteamUserStats/GetSchemaForGame/v2/":
			_ = json.NewEncoder(w).Encode(map[string]any{"game": map[string]any{"availableGameStats": map[string]any{"achievements": bigAch}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srvBig.Close()

	bigClient := NewSteamClient(cfg, nil,
		WithSteamHTTPClient(srvBig.Client()),
		WithSteamBases(srvBig.URL, srvBig.URL),
		WithSteamSleepFn(noSleep),
		WithSteamLimiters(NewTokenBucketLimiter(1, nil, noSleep), NewTokenBucketLimiter(1, nil, noSleep), nil),
	)
	bigStore := &fakeCrawlerStore{meta: map[string]string{}}
	wBig := NewWorker(bigStore, bigClient, cfg)
	if err := wBig.EnrichTitle(context.Background(), 10); err != nil {
		t.Fatalf("EnrichTitle failed: %v", err)
	}
	if len(bigStore.enriched) != 1 || len(bigStore.enriched[0].Reviews) != MaxReviews || len(bigStore.enriched[0].Achievements) != MaxAchievements {
		t.Fatalf("expected capped reviews=%d achievements=%d, got reviews=%d achievements=%d",
			MaxReviews, MaxAchievements, len(bigStore.enriched[0].Reviews), len(bigStore.enriched[0].Achievements))
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wBig.EnrichTitle(cctx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected EnrichTitle to return context.Canceled, got %v", err)
	}
}
