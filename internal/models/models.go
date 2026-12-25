package models

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	MaxPGInt32       = 2_147_483_647
	MaxPlaytimeHours = 1_000_000.0
	MaxTagChars      = 64
	MaxTags          = 20
	MaxRawTagLen     = 2048
)

// DateOnly serializes as "YYYY-MM-DD" in JSON to match the Steam catalog API contract.
type DateOnly struct {
	time.Time
}

// ParseDateOnly parses an ISO YYYY-MM-DD string into a DateOnly.
func ParseDateOnly(raw string) (DateOnly, error) {
	cleaned := strings.TrimSpace(raw)
	t, err := time.Parse("2006-01-02", cleaned)
	if err != nil {
		return DateOnly{}, fmt.Errorf("must be an ISO YYYY-MM-DD date")
	}
	return DateOnly{Time: t.UTC()}, nil
}

func (d DateOnly) MarshalJSON() ([]byte, error) {
	if d.Time.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(d.Time.UTC().Format("2006-01-02"))
}

func (d *DateOnly) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		d.Time = time.Time{}
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("date must be an ISO YYYY-MM-DD string")
	}
	parsed, err := ParseDateOnly(raw)
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

// RuntimeSettings represents the mutable singleton row in runtime_settings.
type RuntimeSettings struct {
	CrawlerEnabled    bool       `json:"crawler_enabled"`
	StorefrontDelayMS int        `json:"storefront_delay_ms"`
	EmbedderEnabled   bool       `json:"embedder_enabled"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

// SearchFilters holds structured SQL filters applied alongside hybrid RRF search.
type SearchFilters struct {
	Tags                []string  `json:"tags"`
	HasKoreanSubtitles  *bool     `json:"has_korean_subtitles"`
	HasKoreanAudio      *bool     `json:"has_korean_audio"`
	MinPlaytimeHours    *float64  `json:"min_playtime_hours"`
	MaxPlaytimeHours    *float64  `json:"max_playtime_hours"`
	MinReviews          *int      `json:"min_reviews"`
	MaxReviews          *int      `json:"max_reviews"`
	MinPositivePct      *int      `json:"min_positive_pct"`
	MaxPriceCents       *int      `json:"max_price_cents"`
	IsFree              *bool     `json:"is_free"`
	DeckVerified        *bool     `json:"deck_verified"`
	HasDemo             *bool     `json:"has_demo"`
	HasOST              *bool     `json:"has_ost"`
	ReleaseAfter        *DateOnly `json:"release_after"`
	ReleaseBefore       *DateOnly `json:"release_before"`
	ExcludeEarlyAccess  bool      `json:"exclude_early_access"`
	ExcludeComingSoon   bool      `json:"exclude_coming_soon"`
}

// NormalizeAndValidate cleans tag strings and checks numeric and date bounds.
func (f *SearchFilters) NormalizeAndValidate() error {
	if f == nil {
		return nil
	}
	if len(f.Tags) > MaxTags*2 {
		return fmt.Errorf("tags must contain at most %d entries", MaxTags*2)
	}
	capHint := min(len(f.Tags), MaxTags)
	cleaned := make([]string, 0, capHint)
	seen := make(map[string]struct{}, capHint)
	for _, raw := range f.Tags {
		if len(raw) > MaxRawTagLen {
			return fmt.Errorf("tag entry exceeds maximum length of %d bytes", MaxRawTagLen)
		}
		if strings.ContainsRune(raw, 0) {
			return fmt.Errorf("tags must not contain NUL bytes")
		}
		for _, part := range strings.Split(raw, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			s = truncateRunes(s, MaxTagChars)
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			cleaned = append(cleaned, s)
			if len(cleaned) >= MaxTags {
				break
			}
		}
		if len(cleaned) >= MaxTags {
			break
		}
	}
	f.Tags = cleaned

	if f.MinPlaytimeHours != nil {
		v := *f.MinPlaytimeHours
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > MaxPlaytimeHours {
			return fmt.Errorf("min_playtime_hours must be between 0 and %g", MaxPlaytimeHours)
		}
	}
	if f.MaxPlaytimeHours != nil {
		v := *f.MaxPlaytimeHours
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > MaxPlaytimeHours {
			return fmt.Errorf("max_playtime_hours must be between 0 and %g", MaxPlaytimeHours)
		}
	}
	if f.MinPlaytimeHours != nil && f.MaxPlaytimeHours != nil && *f.MinPlaytimeHours > *f.MaxPlaytimeHours {
		return fmt.Errorf("min_playtime_hours must be <= max_playtime_hours")
	}
	if f.MinReviews != nil && (*f.MinReviews < 0 || *f.MinReviews > MaxPGInt32) {
		return fmt.Errorf("min_reviews must be between 0 and %d", MaxPGInt32)
	}
	if f.MaxReviews != nil && (*f.MaxReviews < 0 || *f.MaxReviews > MaxPGInt32) {
		return fmt.Errorf("max_reviews must be between 0 and %d", MaxPGInt32)
	}
	if f.MinReviews != nil && f.MaxReviews != nil && *f.MinReviews > *f.MaxReviews {
		return fmt.Errorf("min_reviews must be <= max_reviews")
	}
	if f.MinPositivePct != nil && (*f.MinPositivePct < 0 || *f.MinPositivePct > 100) {
		return fmt.Errorf("min_positive_pct must be between 0 and 100")
	}
	if f.MaxPriceCents != nil && (*f.MaxPriceCents < 0 || *f.MaxPriceCents > MaxPGInt32) {
		return fmt.Errorf("max_price_cents must be between 0 and %d", MaxPGInt32)
	}
	if f.ReleaseAfter != nil && f.ReleaseBefore != nil && !f.ReleaseAfter.IsZero() && !f.ReleaseBefore.IsZero() && f.ReleaseAfter.After(f.ReleaseBefore.Time) {
		return fmt.Errorf("release_after must be <= release_before")
	}
	return nil
}

func truncateRunes(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

type RelatedApp struct {
	AppID       int64  `json:"appid"`
	ParentAppID int64  `json:"parent_appid"`
	AppType     string `json:"app_type"`
	Name        string `json:"name"`
}

type TagInfo struct {
	TagID  int    `json:"tag_id"`
	NameEN string `json:"name_en"`
	NameKO string `json:"name_ko"`
	Weight int    `json:"weight"`
}

type ReviewItem struct {
	RecommendationID         string     `json:"recommendation_id"`
	AppID                    int64      `json:"appid"`
	Language                 string     `json:"language"`
	VotedUp                  bool       `json:"voted_up"`
	ReviewText               string     `json:"review_text"`
	VotesUp                  int        `json:"votes_up"`
	PlaytimeForeverMin       int        `json:"playtime_forever_min"`
	PlaytimeAtReviewMin      int        `json:"playtime_at_review_min"`
	WrittenDuringEarlyAccess bool       `json:"written_during_early_access"`
	SteamDeck                bool       `json:"steam_deck"`
	CreatedAt                *time.Time `json:"created_at"`
}

type AchievementItem struct {
	APIName       string   `json:"api_name"`
	DisplayName   string   `json:"display_name"`
	Description   string   `json:"description"`
	GlobalPercent *float64 `json:"global_percent"`
}

type AchievementSummary struct {
	TotalCount          int               `json:"total_count"`
	AvgGlobalPercent    *float64          `json:"avg_global_percent"`
	RarestGlobalPercent *float64          `json:"rarest_global_percent"`
	Items               []AchievementItem `json:"items"`
}

type PatchNoteItem struct {
	GID             string     `json:"gid"`
	Title           string     `json:"title"`
	ContentsSnippet string     `json:"contents_snippet"`
	PublishedAt     *time.Time `json:"published_at"`
}

type VisualAsset struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

type TitleSummary struct {
	AppID                 int64     `json:"appid"`
	Name                  string    `json:"name"`
	NameKO                string    `json:"name_ko"`
	ShortDescription      string    `json:"short_description"`
	ShortDescriptionKO    string    `json:"short_description_ko"`
	ReleaseDate           *DateOnly `json:"release_date"`
	IsEarlyAccess         bool      `json:"is_early_access"`
	IsComingSoon          bool      `json:"is_coming_soon"`
	IsFree                bool      `json:"is_free"`
	PriceCents            *int      `json:"price_cents"`
	Currency              string    `json:"currency"`
	Developers            []string  `json:"developers"`
	Publishers            []string  `json:"publishers"`
	Genres                []string  `json:"genres"`
	HasKoreanUI           bool      `json:"has_korean_ui"`
	HasKoreanSubtitles    bool      `json:"has_korean_subtitles"`
	HasKoreanAudio        bool      `json:"has_korean_audio"`
	MetacriticScore       *int      `json:"metacritic_score"`
	ReviewScoreDesc       string    `json:"review_score_desc"`
	ReviewsTotal          int       `json:"reviews_total"`
	ReviewsPositive       int       `json:"reviews_positive"`
	ReviewPositivePct     *int      `json:"review_positive_pct"`
	MedianPlaytimeMinutes *int      `json:"median_playtime_minutes"`
	DeckCategory          string    `json:"deck_category"`
	HeaderImageURL        string    `json:"header_image_url"`
	Tags                  []string  `json:"tags"`
	HasDemo               bool      `json:"has_demo"`
	HasOST                bool      `json:"has_ost"`
}

type SearchHit struct {
	Title        TitleSummary   `json:"title"`
	RRFScore     float64        `json:"rrf_score"`
	ChannelRanks map[string]int `json:"channel_ranks"`
}

type SearchResult struct {
	Hits           []SearchHit `json:"hits"`
	Total          int         `json:"total"`
	Limit          int         `json:"limit"`
	Offset         int         `json:"offset"`
	ActiveChannels []string    `json:"active_channels"`
	Warnings       []string    `json:"warnings,omitempty"`
}

type SimilarResult struct {
	SeedTitle      TitleSummary `json:"seed_title"`
	Hits           []SearchHit  `json:"hits"`
	ActiveChannels []string     `json:"active_channels"`
}

type TitleDetails struct {
	Title              TitleSummary       `json:"title"`
	AboutTheGame       string             `json:"about_the_game"`
	Categories         []string           `json:"categories"`
	SupportedLanguages string             `json:"supported_languages"`
	DeckDetails        map[string]any     `json:"deck_details"`
	Screenshots        []string           `json:"screenshots"`
	InlineGIFs         []string           `json:"inline_gifs"`
	MicrotrailerURL    string             `json:"microtrailer_url"`
	TrailerHLSURL      string             `json:"trailer_hls_url"`
	RelatedApps        []RelatedApp       `json:"related_apps"`
	Tags               []TagInfo          `json:"tags"`
	ReviewsEN          []ReviewItem       `json:"reviews_en"`
	ReviewsKO          []ReviewItem       `json:"reviews_ko"`
	ReviewsNegative    []ReviewItem       `json:"reviews_negative"`
	Achievements       AchievementSummary `json:"achievements"`
	PatchNotes         []PatchNoteItem    `json:"patch_notes"`
	SimilarAppIDs      []int64            `json:"similar_appids"`
	LastModifiedSteam  *time.Time         `json:"last_modified_steam"`
	UpdatedAt          *time.Time         `json:"updated_at"`
}

type CrawlerStatus struct {
	Running       bool       `json:"running"`
	Phase         string     `json:"phase"`
	CurrentAppID  *int64     `json:"current_appid"`
	Last429At     *time.Time `json:"last_429_at"`
	Total429Count int        `json:"total_429_count"`
	LastError     string     `json:"last_error"`
	LastCycleAt   *time.Time `json:"last_cycle_at"`
}

type EmbedderStatus struct {
	Running         bool       `json:"running"`
	ActiveChannel   *string    `json:"active_channel"`
	GPUWorkerStatus string     `json:"gpu_worker_status"`
	LastError       string     `json:"last_error"`
	LastCycleAt     *time.Time `json:"last_cycle_at"`
}

type CatalogStats struct {
	TotalTitles          int             `json:"total_titles"`
	BasicSynced          int             `json:"basic_synced"`
	DetailsSynced        int             `json:"details_synced"`
	ReviewsSynced        int             `json:"reviews_synced"`
	ExtrasSynced         int             `json:"extras_synced"`
	RelatedAppsCount     int             `json:"related_apps_count"`
	TagsCount            int             `json:"tags_count"`
	ReviewsCount         int             `json:"reviews_count"`
	AchievementsCount    int             `json:"achievements_count"`
	PatchNotesCount      int             `json:"patch_notes_count"`
	SimilarTitlesCount   int             `json:"similar_titles_count"`
	TextEmbedded         int             `json:"text_embedded"`
	VisualEmbeddedTitles int             `json:"visual_embedded_titles"`
	VisualEmbeddedFrames int             `json:"visual_embedded_frames"`
	AudioEmbedded        int             `json:"audio_embedded"`
	ErrorTitles          int             `json:"error_titles"`
	RuntimeSettings      RuntimeSettings `json:"runtime_settings"`
	Crawler              CrawlerStatus   `json:"crawler"`
	Embedder             EmbedderStatus  `json:"embedder"`
	Last429At            *time.Time      `json:"last_429_at"`
	Total429Count        int             `json:"total_429_count"`
}

// PublicCrawlerStatus exposes non-sensitive crawler telemetry for public/MCP responses.
type PublicCrawlerStatus struct {
	Running     bool       `json:"running"`
	Phase       string     `json:"phase"`
	LastCycleAt *time.Time `json:"last_cycle_at"`
}

// PublicEmbedderStatus exposes non-sensitive embedder telemetry for public/MCP responses.
type PublicEmbedderStatus struct {
	Running       bool       `json:"running"`
	ActiveChannel *string    `json:"active_channel"`
	LastCycleAt   *time.Time `json:"last_cycle_at"`
}

// PublicCatalogStats projects non-sensitive catalog coverage and worker state for public/MCP callers.
type PublicCatalogStats struct {
	TotalTitles          int                  `json:"total_titles"`
	BasicSynced          int                  `json:"basic_synced"`
	DetailsSynced        int                  `json:"details_synced"`
	ReviewsSynced        int                  `json:"reviews_synced"`
	ExtrasSynced         int                  `json:"extras_synced"`
	RelatedAppsCount     int                  `json:"related_apps_count"`
	TagsCount            int                  `json:"tags_count"`
	ReviewsCount         int                  `json:"reviews_count"`
	AchievementsCount    int                  `json:"achievements_count"`
	PatchNotesCount      int                  `json:"patch_notes_count"`
	SimilarTitlesCount   int                  `json:"similar_titles_count"`
	TextEmbedded         int                  `json:"text_embedded"`
	VisualEmbeddedTitles int                  `json:"visual_embedded_titles"`
	VisualEmbeddedFrames int                  `json:"visual_embedded_frames"`
	AudioEmbedded        int                  `json:"audio_embedded"`
	Crawler              PublicCrawlerStatus  `json:"crawler"`
	Embedder             PublicEmbedderStatus `json:"embedder"`
}

// ToPublic strips internal error strings, rate-limit diagnostics, and mutable runtime settings.
func (s CatalogStats) ToPublic() PublicCatalogStats {
	return PublicCatalogStats{
		TotalTitles:          s.TotalTitles,
		BasicSynced:          s.BasicSynced,
		DetailsSynced:        s.DetailsSynced,
		ReviewsSynced:        s.ReviewsSynced,
		ExtrasSynced:         s.ExtrasSynced,
		RelatedAppsCount:     s.RelatedAppsCount,
		TagsCount:            s.TagsCount,
		ReviewsCount:         s.ReviewsCount,
		AchievementsCount:    s.AchievementsCount,
		PatchNotesCount:      s.PatchNotesCount,
		SimilarTitlesCount:   s.SimilarTitlesCount,
		TextEmbedded:         s.TextEmbedded,
		VisualEmbeddedTitles: s.VisualEmbeddedTitles,
		VisualEmbeddedFrames: s.VisualEmbeddedFrames,
		AudioEmbedded:        s.AudioEmbedded,
		Crawler: PublicCrawlerStatus{
			Running:     s.Crawler.Running,
			Phase:       s.Crawler.Phase,
			LastCycleAt: s.Crawler.LastCycleAt,
		},
		Embedder: PublicEmbedderStatus{
			Running:       s.Embedder.Running,
			ActiveChannel: s.Embedder.ActiveChannel,
			LastCycleAt:   s.Embedder.LastCycleAt,
		},
	}
}
