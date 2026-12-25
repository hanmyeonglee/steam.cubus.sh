package search

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pgvector/pgvector-go"

	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/models"
)

func TestReciprocalRankFusion(t *testing.T) {
	fused, err := ReciprocalRankFusion(map[string][]int64{
		"fts":    {100, 200, 300},
		"text":   {200, 100, 400},
		"visual": {200, 500},
	}, 60, nil)
	if err != nil {
		t.Fatalf("RRF failed: %v", err)
	}
	if len(fused) != 5 {
		t.Fatalf("expected 5 fused items, got %d", len(fused))
	}
	if fused[0].AppID != 200 {
		t.Fatalf("expected appid 200 ranked #1, got %d", fused[0].AppID)
	}
	if fused[0].ChannelRanks["visual"] != 1 || fused[0].ChannelRanks["fts"] != 2 {
		t.Fatalf("unexpected channel ranks: %+v", fused[0].ChannelRanks)
	}
}

func TestBuildFilterClausesAndSQLInjectionSafety(t *testing.T) {
	if _, _, err := BuildFilterClauses(&models.SearchFilters{}, "t; DROP TABLE titles;--", 1); err == nil {
		t.Fatal("expected invalid alias rejection")
	}

	bTrue := true
	minRev := 20
	maxPrice := 1999
	minHours := 2.5
	f := &models.SearchFilters{
		Tags:               []string{"Roguelike'; DROP TABLE titles;--"},
		HasKoreanSubtitles: &bTrue,
		MinReviews:         &minRev,
		MaxPriceCents:      &maxPrice,
		MinPlaytimeHours:   &minHours,
		DeckVerified:       &bTrue,
		HasDemo:            &bTrue,
		ExcludeEarlyAccess: true,
	}

	sql, params, channels, err := BuildHybridSearchSQL(HybridSQLParams{
		TextQuery:        "cozy %pixel_art\\test",
		TextVecLiteral:   "[0.1,0.2]",
		VisualVecLiteral: "[0.3,0.4]",
		AudioVecLiteral:  "[0.5,0.6]",
		Filters:          f,
		Limit:            20,
		Offset:           0,
		RRFK:             60,
	})
	if err != nil {
		t.Fatalf("BuildHybridSearchSQL failed: %v", err)
	}
	if strings.Contains(sql, "DROP TABLE") {
		t.Fatal("user tag value must never be interpolated into SQL")
	}
	if len(channels) != 4 {
		t.Fatalf("expected 4 active channels, got %v", channels)
	}
	if len(params) < 12 {
		t.Fatalf("expected parameterized arguments, got %d", len(params))
	}
	if got := EscapeLike(`100%_raw\`); got != `%100\%\_raw\\%` {
		t.Fatalf("unexpected EscapeLike output: %q", got)
	}
}

func TestIsRenderableImageURL(t *testing.T) {
	if !IsRenderableImageURL("https://shared.fastly.steamstatic.com/a.gif?t=1") {
		t.Fatal("gif should be renderable")
	}
	if !IsRenderableImageURL("https://shared.fastly.steamstatic.com/ss.jpg") {
		t.Fatal("jpg should be renderable")
	}
	if IsRenderableImageURL("https://shared.fastly.steamstatic.com/clip.mp4?t=1") {
		t.Fatal("mp4 must not be treated as renderable static/GIF image")
	}
	if IsRenderableImageURL("https://shared.fastly.steamstatic.com/clip.webm") {
		t.Fatal("webm must not be treated as renderable static/GIF image")
	}
}

func TestBuildHybridSearchSQLUnfilteredSkipsFilterCTE(t *testing.T) {
	sqlBrowse, _, _, err := BuildHybridSearchSQL(HybridSQLParams{
		Limit:  10,
		Offset: 0,
	})
	if err != nil {
		t.Fatalf("unfiltered browse SQL failed: %v", err)
	}
	if strings.Contains(sqlBrowse, "filtered_titles") {
		t.Fatalf("unfiltered browse must not emit filtered_titles CTE: %s", sqlBrowse)
	}
	if !strings.Contains(sqlBrowse, "pg_class") {
		t.Fatalf("unfiltered browse should use fast reltuples count: %s", sqlBrowse)
	}

	sqlHybrid, _, channels, err := BuildHybridSearchSQL(HybridSQLParams{
		TextQuery:        "roguelike",
		TextVecLiteral:   "[0.1,0.2]",
		VisualVecLiteral: "[0.3,0.4]",
		AudioVecLiteral:  "[0.5,0.6]",
		Limit:            10,
		Offset:           0,
	})
	if err != nil {
		t.Fatalf("unfiltered hybrid SQL failed: %v", err)
	}
	if len(channels) != 4 {
		t.Fatalf("expected 4 channels, got %v", channels)
	}
	if strings.Contains(sqlHybrid, "filtered_titles") {
		t.Fatalf("unfiltered hybrid must not emit filtered_titles CTE: %s", sqlHybrid)
	}
	if !strings.Contains(sqlHybrid, "page AS (") {
		t.Fatalf("hybrid query should paginate before summary hydration: %s", sqlHybrid)
	}
}

func TestBuildHybridSearchSQLFilteredModes(t *testing.T) {
	bTrue := true
	// Broad filtered query must mark filtered_titles AS NOT MATERIALIZED so PG inlines into HNSW scans.
	sqlBroad, _, channelsBroad, err := BuildHybridSearchSQL(HybridSQLParams{
		TextQuery:        "roguelike",
		TextVecLiteral:   "[0.1,0.2]",
		VisualVecLiteral: "[0.3,0.4]",
		Filters:          &models.SearchFilters{HasKoreanSubtitles: &bTrue},
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("broad filtered SQL failed: %v", err)
	}
	if len(channelsBroad) != 3 {
		t.Fatalf("expected 3 channels, got %v", channelsBroad)
	}
	if !strings.Contains(sqlBroad, "filtered_titles AS NOT MATERIALIZED (") {
		t.Fatalf("broad filtered SQL must use NOT MATERIALIZED CTE: %s", sqlBroad)
	}

	// Selective exact-ID query must bypass filtered_titles/HNSW and use ANY($1::bigint[]) with + 0 exact sort.
	sqlExact, exactParams, channelsExact, err := BuildHybridSearchSQL(HybridSQLParams{
		TextQuery:        "rugby",
		TextVecLiteral:   "[0.1,0.2]",
		VisualVecLiteral: "[0.3,0.4]",
		AudioVecLiteral:  "[0.5,0.6]",
		Filters:          &models.SearchFilters{HasKoreanSubtitles: &bTrue},
		FilteredAppIDs:   []int64{10, 20, 30},
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("exact filtered SQL failed: %v", err)
	}
	if len(channelsExact) != 4 {
		t.Fatalf("expected 4 channels, got %v", channelsExact)
	}
	if strings.Contains(sqlExact, "filtered_titles") {
		t.Fatalf("exact ID SQL must not emit filtered_titles CTE: %s", sqlExact)
	}
	if !strings.Contains(sqlExact, "e.appid = ANY($1::bigint[])") ||
		!strings.Contains(sqlExact, "v.appid = ANY($1::bigint[])") ||
		!strings.Contains(sqlExact, "a.appid = ANY($1::bigint[])") ||
		!strings.Contains(sqlExact, "t.appid = ANY($1::bigint[])") {
		t.Fatalf("exact ID SQL must bind $1::bigint[] across all channels: %s", sqlExact)
	}
	if !strings.Contains(sqlExact, "+ 0 ASC") {
		t.Fatalf("exact ID SQL must force exact cosine sort instead of HNSW scan: %s", sqlExact)
	}
	if strings.Contains(sqlExact, "visual_nearest_frames") {
		t.Fatalf("exact visual SQL should aggregate directly in visual_best without frame limit: %s", sqlExact)
	}
	ids, ok := exactParams[0].([]int64)
	if !ok || len(ids) != 3 || ids[0] != 10 || ids[2] != 30 {
		t.Fatalf("expected $1 to be exact []int64 IDs, got %#v", exactParams[0])
	}
}

func TestVectorCacheLRUAndSingleflight(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	c := newVectorCache(2)
	c.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	k1 := vectorCacheKey{"text", "bge-m3", "q1"}
	k2 := vectorCacheKey{"text", "bge-m3", "q2"}
	k3 := vectorCacheKey{"text", "bge-m3", "q3"}
	v1 := pgvector.NewHalfVector([]float32{0.1, 0.2})
	v2 := pgvector.NewHalfVector([]float32{0.2})
	v3 := pgvector.NewHalfVector([]float32{0.3})

	var calls atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]pgvector.HalfVector, 8)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := c.getOrCompute(context.Background(), k1, func(context.Context) (pgvector.HalfVector, error) {
				calls.Add(1)
				<-gate
				return v1, nil
			})
			if err != nil {
				t.Errorf("unexpected err: %v", err)
			}
			results[idx] = v
		}(i)
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 singleflight call, got %d", calls.Load())
	}
	for i, r := range results {
		if len(r.Slice()) != 2 || r.Slice()[0] != 0.1 || r.Slice()[1] != 0.2 {
			t.Fatalf("result[%d] = %v", i, r.Slice())
		}
	}

	// LRU eviction: touch k1, insert k2, k3 -> k2 evicted, k1 and k3 remain.
	c.put(k2, v2)
	if _, ok := c.get(k1); !ok {
		t.Fatal("expected k1 in cache")
	}
	c.put(k3, v3)
	if _, ok := c.get(k2); ok {
		t.Fatal("expected LRU entry k2 to be evicted")
	}
	if _, ok := c.get(k1); !ok {
		t.Fatal("expected MRU entry k1 to remain")
	}
	if _, ok := c.get(k3); !ok {
		t.Fatal("expected k3 to remain")
	}

	// Unicode NFC + whitespace normalization maps equivalent queries to the same entry.
	cNorm := newVectorCache(8)
	vNorm := pgvector.NewHalfVector([]float32{0.7, 0.8})
	cNorm.put(vectorCacheKey{"text", "bge-m3", "  cafe\u0301   roguelike\t\n"}, vNorm)
	gotNorm, ok := cNorm.get(vectorCacheKey{"text", "bge-m3", "caf\u00e9 roguelike"})
	if !ok || len(gotNorm.Slice()) != 2 || gotNorm.Slice()[0] != 0.7 {
		t.Fatalf("expected NFC+whitespace normalized cache hit, got ok=%v vec=%v", ok, gotNorm.Slice())
	}

	// 2-hour TTL expiration evicts stale entries cleanly.
	nowMu.Lock()
	now = now.Add(defaultVectorCacheTTL + time.Second)
	nowMu.Unlock()
	if _, ok := c.get(k1); ok {
		t.Fatal("expected k1 to expire after 2h TTL")
	}

	// Leader cancellation must NOT abort shared GPU compute for a live follower (single compute call!).
	cDetached := newVectorCache(8)
	kShared := vectorCacheKey{"text", "bge-m3", "shared_query"}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	started := make(chan struct{})
	releaseCompute := make(chan struct{})
	var sharedCalls atomic.Int32
	vShared := pgvector.NewHalfVector([]float32{0.42, 0.58})

	var wg2 sync.WaitGroup
	wg2.Add(2)
	var leaderErr error
	go func() {
		defer wg2.Done()
		_, leaderErr = cDetached.getOrCompute(leaderCtx, kShared, func(computeCtx context.Context) (pgvector.HalfVector, error) {
			sharedCalls.Add(1)
			close(started)
			select {
			case <-releaseCompute:
				if computeCtx.Err() != nil {
					return pgvector.HalfVector{}, computeCtx.Err()
				}
				return vShared, nil
			case <-computeCtx.Done():
				return pgvector.HalfVector{}, computeCtx.Err()
			}
		})
	}()

	var followerVal pgvector.HalfVector
	var followerErr error
	go func() {
		defer wg2.Done()
		<-started
		followerVal, followerErr = cDetached.getOrCompute(context.Background(), kShared, func(context.Context) (pgvector.HalfVector, error) {
			sharedCalls.Add(1)
			return pgvector.HalfVector{}, errors.New("follower should not launch duplicate compute")
		})
	}()

	<-started
	time.Sleep(15 * time.Millisecond)
	cancelLeader()
	time.Sleep(15 * time.Millisecond)
	close(releaseCompute)
	wg2.Wait()

	if !errors.Is(leaderErr, context.Canceled) {
		t.Fatalf("expected leader to return context.Canceled, got %v", leaderErr)
	}
	if followerErr != nil || len(followerVal.Slice()) != 2 || followerVal.Slice()[0] != 0.42 {
		t.Fatalf("follower should receive completed shared vector, got val=%v err=%v", followerVal.Slice(), followerErr)
	}
	if sharedCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 shared compute call despite leader cancel, got %d", sharedCalls.Load())
	}

	// Panic inside compute must recover and clean up inflight so subsequent callers do not deadlock.
	kPanic := vectorCacheKey{"text", "bge-m3", "q_panic"}
	_, panicErr := cDetached.getOrCompute(context.Background(), kPanic, func(context.Context) (pgvector.HalfVector, error) {
		panic("boom")
	})
	if !errors.Is(panicErr, errSingleflightPanicked) {
		t.Fatalf("expected errSingleflightPanicked, got %v", panicErr)
	}
	vRec := pgvector.NewHalfVector([]float32{0.9})
	v, err := cDetached.getOrCompute(context.Background(), kPanic, func(context.Context) (pgvector.HalfVector, error) {
		return vRec, nil
	})
	if err != nil || len(v.Slice()) != 1 || v.Slice()[0] != 0.9 {
		t.Fatalf("expected clean recovery after panic, got val=%v err=%v", v.Slice(), err)
	}
}

func TestBuildHybridSearchSQLBinaryHalfVector(t *testing.T) {
	tv := pgvector.NewHalfVector([]float32{0.1, 0.2})
	vv := pgvector.NewHalfVector([]float32{0.3, 0.4})
	av := pgvector.NewHalfVector([]float32{0.5, 0.6})

	sql, params, channels, err := BuildHybridSearchSQL(HybridSQLParams{
		TextVec:   &tv,
		VisualVec: &vv,
		AudioVec:  &av,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("BuildHybridSearchSQL binary failed: %v", err)
	}
	if len(channels) != 3 {
		t.Fatalf("expected 3 vector channels, got %v", channels)
	}
	if !strings.Contains(sql, "title_embeddings_text") || !strings.Contains(sql, "title_embeddings_visual") || !strings.Contains(sql, "title_embeddings_audio") {
		t.Fatalf("missing embedding CTEs in SQL: %s", sql)
	}
	halfvecCount := 0
	for _, p := range params {
		if _, ok := p.(pgvector.HalfVector); ok {
			halfvecCount++
		}
	}
	if halfvecCount != 3 {
		t.Fatalf("expected 3 binary pgvector.HalfVector params, got %d (%#v)", halfvecCount, params)
	}
}

type fakeHNSWExecer struct {
	failCombined bool
	failEF       bool
	calls        []string
}

func (f *fakeHNSWExecer) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.calls = append(f.calls, sql)
	if f.failCombined && strings.Contains(sql, "hnsw.iterative_scan") {
		return pgconn.CommandTag{}, errors.New("unrecognized configuration parameter")
	}
	if f.failEF && strings.Contains(sql, "hnsw.ef_search") {
		return pgconn.CommandTag{}, errors.New("unrecognized configuration parameter")
	}
	return pgconn.CommandTag{}, nil
}

func TestConfigureHNSWSearchSingleProbeAndFastPath(t *testing.T) {
	ctx := context.Background()

	// Modern pgvector: 1 savepoint probe (3 execs), then 1 single exec forever after.
	svc := NewService(nil, nil)
	ex := &fakeHNSWExecer{}
	svc.configureHNSWSearch(ctx, ex, true, 120)
	if len(ex.calls) != 3 {
		t.Fatalf("expected 3 execs on initial probe (SAVEPOINT + combined set_config + RELEASE), got %d: %v", len(ex.calls), ex.calls)
	}
	if svc.hnswCaps.Load() != hnswCapsFull {
		t.Fatalf("expected hnswCapsFull, got %d", svc.hnswCaps.Load())
	}

	ex.calls = nil
	svc.configureHNSWSearch(ctx, ex, true, 140)
	if len(ex.calls) != 1 || strings.Contains(ex.calls[0], "SAVEPOINT") {
		t.Fatalf("expected single non-savepoint set_config call after probe, got %v", ex.calls)
	}

	// Older pgvector (no iterative_scan): falls back to ef_search only.
	svcOld := NewService(nil, nil)
	exOld := &fakeHNSWExecer{failCombined: true}
	svcOld.configureHNSWSearch(ctx, exOld, true, 100)
	if svcOld.hnswCaps.Load() != hnswCapsEFOnly {
		t.Fatalf("expected hnswCapsEFOnly, got %d", svcOld.hnswCaps.Load())
	}
	exOld.calls = nil
	svcOld.configureHNSWSearch(ctx, exOld, true, 100)
	if len(exOld.calls) != 1 || !strings.Contains(exOld.calls[0], "hnsw.ef_search") || strings.Contains(exOld.calls[0], "iterative_scan") {
		t.Fatalf("expected single ef_search call for older pgvector, got %v", exOld.calls)
	}

	// No HNSW settings supported: caches hnswCapsNone -> 0 calls thereafter.
	svcNone := NewService(nil, nil)
	exNone := &fakeHNSWExecer{failCombined: true, failEF: true}
	svcNone.configureHNSWSearch(ctx, exNone, true, 100)
	if svcNone.hnswCaps.Load() != hnswCapsNone {
		t.Fatalf("expected hnswCapsNone, got %d", svcNone.hnswCaps.Load())
	}
	exNone.calls = nil
	svcNone.configureHNSWSearch(ctx, exNone, true, 100)
	if len(exNone.calls) != 0 {
		t.Fatalf("expected 0 exec calls when HNSW GUCs unsupported, got %v", exNone.calls)
	}
}

func TestGetCatalogStatsSQLAndSingleflightCache(t *testing.T) {
	// SQL consolidation checks: 1 crawl_state scan via FILTER, 1 title_embeddings_visual scan.
	if got := strings.Count(catalogStatsSQL, "FROM crawl_state"); got != 1 {
		t.Fatalf("expected 1 consolidated crawl_state scan, got %d", got)
	}
	if !strings.Contains(catalogStatsSQL, "COUNT(*) FILTER (WHERE basic_synced_at IS NOT NULL)") {
		t.Fatalf("expected COUNT(*) FILTER consolidation in catalogStatsSQL: %s", catalogStatsSQL)
	}
	if got := strings.Count(catalogStatsSQL, "FROM title_embeddings_visual"); got != 1 {
		t.Fatalf("expected 1 consolidated title_embeddings_visual scan, got %d", got)
	}

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	svc := NewService(nil, nil)
	svc.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	db429 := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	var loadCalls atomic.Int32
	gate := make(chan struct{})
	var failNext atomic.Bool

	svc.statsLoader = func(ctx context.Context) (catalogStatsSnapshot, error) {
		n := loadCalls.Add(1)
		if n == 1 {
			<-gate
		}
		if failNext.Load() {
			return catalogStatsSnapshot{}, errors.New("db hiccup")
		}
		return catalogStatsSnapshot{
			stats: models.CatalogStats{
				TotalTitles:          1000 + int(n),
				BasicSynced:          900,
				VisualEmbeddedTitles: 50,
				VisualEmbeddedFrames: 200,
			},
			dbLast429:  &db429,
			dbTotal429: 3,
		}, nil
	}

	// Concurrent stampede -> exactly 1 DB load, each caller gets its own live crawler/embedder overlay.
	var wg sync.WaitGroup
	out := make([]models.CatalogStats, 8)
	for i := range out {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cs := models.CrawlerStatus{Running: true, Phase: "details", Total429Count: idx}
			es := models.EmbedderStatus{Running: idx%2 == 0, GPUWorkerStatus: "ok"}
			st, err := svc.GetCatalogStats(context.Background(), cs, es)
			if err != nil {
				t.Errorf("GetCatalogStats[%d] failed: %v", idx, err)
				return
			}
			out[idx] = st
		}(i)
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	if loadCalls.Load() != 1 {
		t.Fatalf("expected 1 singleflight DB load, got %d", loadCalls.Load())
	}
	for i, st := range out {
		if st.TotalTitles != 1001 || st.Crawler.Total429Count != i || st.Total429Count != max(i, 3) {
			t.Fatalf("unexpected stats[%d]: %+v", i, st)
		}
	}

	// Cache hit within 15s overlays new live status without touching DB.
	live429 := now.Add(-1 * time.Minute)
	stHit, err := svc.GetCatalogStats(
		context.Background(),
		models.CrawlerStatus{Phase: "refresh", Last429At: &live429, Total429Count: 9},
		models.EmbedderStatus{Running: true, GPUWorkerStatus: "busy"},
	)
	if err != nil {
		t.Fatalf("cached GetCatalogStats failed: %v", err)
	}
	if loadCalls.Load() != 1 {
		t.Fatalf("expected cache hit with 0 new DB loads, got %d", loadCalls.Load())
	}
	if stHit.Crawler.Phase != "refresh" || stHit.Embedder.GPUWorkerStatus != "busy" || stHit.Total429Count != 9 || stHit.Last429At == nil || !stHit.Last429At.Equal(live429) {
		t.Fatalf("live status overlay mismatch on cache hit: %+v", stHit)
	}

	// Advance past 15s TTL: transient error is not cached, next call succeeds.
	nowMu.Lock()
	now = now.Add(16 * time.Second)
	nowMu.Unlock()
	failNext.Store(true)
	if _, err := svc.GetCatalogStats(context.Background(), models.CrawlerStatus{}, models.EmbedderStatus{}); err == nil {
		t.Fatal("expected error from failing loader after TTL expiry")
	}
	failNext.Store(false)
	stRefreshed, err := svc.GetCatalogStats(context.Background(), models.CrawlerStatus{}, models.EmbedderStatus{})
	if err != nil {
		t.Fatalf("refreshed GetCatalogStats failed: %v", err)
	}
	if stRefreshed.TotalTitles != 1003 || loadCalls.Load() != 3 {
		t.Fatalf("expected fresh load #3 after error, got total=%d calls=%d", stRefreshed.TotalTitles, loadCalls.Load())
	}
}

type fakeGPUEmbedder struct {
	available bool
	delay     time.Duration
	err       error
}

func (f *fakeGPUEmbedder) Available() bool { return f.available }
func (f *fakeGPUEmbedder) ModelIDs() (string, string, string) {
	return "bge-m3", "siglip2", "clap"
}
func (f *fakeGPUEmbedder) waitOrErr(ctx context.Context) error {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.err
}
func (f *fakeGPUEmbedder) EmbedText(ctx context.Context, _ []string, _ gpuclient.Priority) ([][]float32, error) {
	return nil, f.waitOrErr(ctx)
}
func (f *fakeGPUEmbedder) EmbedImageText(ctx context.Context, _ []string, _ gpuclient.Priority) ([][]float32, error) {
	return nil, f.waitOrErr(ctx)
}
func (f *fakeGPUEmbedder) EmbedImages(ctx context.Context, _ [][]byte, _ gpuclient.Priority) ([][]float32, error) {
	return nil, f.waitOrErr(ctx)
}
func (f *fakeGPUEmbedder) EmbedAudioText(ctx context.Context, _ []string, _ gpuclient.Priority) ([][]float32, error) {
	return nil, f.waitOrErr(ctx)
}
func (f *fakeGPUEmbedder) EmbedAudio(ctx context.Context, _ [][]byte, _ int, _ gpuclient.Priority) ([][]float32, error) {
	return nil, f.waitOrErr(ctx)
}

func TestSearchTitlesVisualAudioOnlyGPUFailureGuard(t *testing.T) {
	cases := []struct {
		name   string
		gpu    gpuclient.Embedder
		params SearchParams
	}{
		{
			name:   "visual_only_gpu_unavailable",
			gpu:    &fakeGPUEmbedder{available: false},
			params: SearchParams{VisualQuery: "neon pixel art", Limit: 15, Offset: 5},
		},
		{
			name:   "audio_only_gpu_error",
			gpu:    &fakeGPUEmbedder{available: true, err: gpuclient.ErrGPUWorkerUnavailable},
			params: SearchParams{AudioQuery: "melancholic piano", Limit: 10},
		},
		{
			name:   "visual_only_embed_timeout",
			gpu:    &fakeGPUEmbedder{available: true, delay: 500 * time.Millisecond},
			params: SearchParams{VisualQuery: "hand-drawn watercolor", Limit: 10},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, tc.gpu) // nil DB proves it never falls through to Browse SQL!
			svc.embedTimeout = 25 * time.Millisecond
			res, err := svc.SearchTitles(context.Background(), tc.params)
			if err != nil {
				t.Fatalf("expected graceful empty result, got err=%v", err)
			}
			if len(res.Hits) != 0 || res.Total != 0 || len(res.ActiveChannels) != 0 {
				t.Fatalf("expected empty hits/channels, got %+v", res)
			}
			if len(res.Warnings) == 0 || res.Warnings[0] != "gpu_worker_unavailable" {
				t.Fatalf("expected gpu_worker_unavailable warning, got %v", res.Warnings)
			}
		})
	}
}

func TestResolveSeedTitleSQLUsesTrigramIndex(t *testing.T) {
	fromIdx := strings.Index(resolveSeedTitleByNameSQL, "FROM titles t")
	if fromIdx < 0 {
		t.Fatalf("unexpected resolveSeedTitleByNameSQL structure: %s", resolveSeedTitleByNameSQL)
	}
	tail := resolveSeedTitleByNameSQL[fromIdx:]
	whereIdx := strings.Index(tail, "WHERE")
	orderIdx := strings.Index(tail, "ORDER BY")
	if whereIdx < 0 || orderIdx < 0 || orderIdx <= whereIdx {
		t.Fatalf("unexpected resolveSeedTitleByNameSQL outer query: %s", tail)
	}
	whereClause := tail[whereIdx:orderIdx]
	orderClause := tail[orderIdx:]

	if strings.Contains(whereClause, "LOWER(") {
		t.Fatalf("WHERE clause must not contain LOWER() predicates that defeat GIN trigram indexes: %s", whereClause)
	}
	if !strings.Contains(whereClause, "t.name ILIKE $2") || !strings.Contains(whereClause, "t.name_ko ILIKE $2") {
		t.Fatalf("WHERE clause must keep trigram-indexable ILIKE predicates: %s", whereClause)
	}
	if !strings.Contains(orderClause, "LOWER(t.name) = LOWER($1)") {
		t.Fatalf("ORDER BY must retain exact-match priority: %s", orderClause)
	}
}
