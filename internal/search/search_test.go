package search

import (
	"strings"
	"testing"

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
