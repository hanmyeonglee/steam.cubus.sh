package search

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	c := newVectorCache(2)
	k1 := vectorCacheKey{"text", "bge-m3", "q1"}
	k2 := vectorCacheKey{"text", "bge-m3", "q2"}
	k3 := vectorCacheKey{"text", "bge-m3", "q3"}

	var calls atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := c.getOrCompute(context.Background(), k1, func(context.Context) (string, error) {
				calls.Add(1)
				<-gate
				return "[0.1,0.2]", nil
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
		if r != "[0.1,0.2]" {
			t.Fatalf("result[%d] = %q", i, r)
		}
	}

	// LRU eviction: touch k1, insert k2, k3 -> k1 stays or k2 evicted depending on access order.
	c.put(k2, "[0.2]")
	if _, ok := c.get(k1); !ok {
		t.Fatal("expected k1 in cache")
	}
	c.put(k3, "[0.3]")
	if _, ok := c.get(k2); ok {
		t.Fatal("expected LRU entry k2 to be evicted")
	}
	if _, ok := c.get(k1); !ok {
		t.Fatal("expected MRU entry k1 to remain")
	}
	if _, ok := c.get(k3); !ok {
		t.Fatal("expected k3 to remain")
	}

	// Leader cancellation & deadline expiration must not poison a waiting follower.
	for _, tc := range []struct {
		name string
		key  vectorCacheKey
		mk   func() (context.Context, context.CancelFunc)
	}{
		{"leader_canceled", vectorCacheKey{"text", "bge-m3", "q4"}, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}},
		{"leader_deadline", vectorCacheKey{"text", "bge-m3", "q5"}, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 25*time.Millisecond)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaderCtx, cancelLeader := tc.mk()
			defer cancelLeader()
			started := make(chan struct{})
			var lCalls atomic.Int32
			var wg2 sync.WaitGroup
			wg2.Add(2)
			go func() {
				defer wg2.Done()
				_, _ = c.getOrCompute(leaderCtx, tc.key, func(ctx context.Context) (string, error) {
					lCalls.Add(1)
					close(started)
					<-ctx.Done()
					return "", ctx.Err()
				})
			}()
			var followerVal string
			var followerErr error
			go func() {
				defer wg2.Done()
				<-started
				// Launch follower while leader is still blocked inside compute so it joins inflight.
				followerVal, followerErr = c.getOrCompute(context.Background(), tc.key, func(context.Context) (string, error) {
					lCalls.Add(1)
					return "[0.4]", nil
				})
			}()
			<-started
			time.Sleep(10 * time.Millisecond)
			if tc.name == "leader_canceled" {
				cancelLeader()
			}
			wg2.Wait()
			if followerErr != nil || followerVal != "[0.4]" || lCalls.Load() != 2 {
				t.Fatalf("follower failed after %s: val=%q err=%v calls=%d", tc.name, followerVal, followerErr, lCalls.Load())
			}
		})
	}

	// Panic inside compute must clean up inflight so subsequent callers do not deadlock.
	kPanic := vectorCacheKey{"text", "bge-m3", "q_panic"}
	func() {
		defer func() { _ = recover() }()
		_, _ = c.getOrCompute(context.Background(), kPanic, func(context.Context) (string, error) {
			panic("boom")
		})
	}()
	v, err := c.getOrCompute(context.Background(), kPanic, func(context.Context) (string, error) {
		return "[0.9]", nil
	})
	if err != nil || v != "[0.9]" {
		t.Fatalf("expected clean recovery after panic, got val=%q err=%v", v, err)
	}
}
