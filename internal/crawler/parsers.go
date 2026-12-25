package crawler

import (
	"fmt"
	"html"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
)

const (
	MaxRelatedApps  = 100
	MaxReviews      = 100
	MaxAchievements = 500
	MinReleaseYear  = 1970
	MaxReleaseYear  = 2100
)

var (
	htmlTagRe       = regexp.MustCompile(`<[^>]+>`)
	whitespaceRe    = regexp.MustCompile(`\s+`)
	inlineAnimURLRe = regexp.MustCompile(`(?i)(?:src|data-src|poster|href)\s*=\s*["']([^"']+\.(?:gif|webm|mp4)(?:\?[^"'#]*)?(?:#[^"']*)?)["']`)
	koreanAudioRe   = regexp.MustCompile(`(?i)korean\s*<strong>\s*\*\s*</strong>`)
	koreanAnyRe     = regexp.MustCompile(`(?i)\bkorean\b`)
	langLegendRe    = regexp.MustCompile(`(?i)\*\s*languages with full audio support.*$`)
	koDateRe        = regexp.MustCompile(`(\d{4})\s*년\s*(\d{1,2})\s*월\s*(\d{1,2})\s*일`)

	enDateLayouts = []string{
		"2 Jan, 2006",
		"Jan 2, 2006",
		"2 January, 2006",
		"January 2, 2006",
		"2006-01-02",
	}

	deckCategoryMap = map[int]string{
		0: "unknown",
		1: "unsupported",
		2: "playable",
		3: "verified",
	}
)

// TagWeight pairs a Steam tag ID with its vote weight.
type TagWeight struct {
	TagID  int
	Weight int
}

// ParsedTitle holds normalized fields parsed from Steam browse or appdetails payloads.
type ParsedTitle struct {
	AppID              int64
	Name               string
	NameKO             string
	ShortDescription   string
	ShortDescriptionKO string
	AboutTheGame       string
	ReleaseDate        *models.DateOnly
	IsEarlyAccess      bool
	IsComingSoon       bool
	IsFree             bool
	PriceCents         *int
	Currency           string
	Developers         []string
	Publishers         []string
	Genres             []string
	Categories         []string
	SupportedLanguages string
	HasKoreanUI        bool
	HasKoreanSubtitles bool
	HasKoreanAudio     bool
	MetacriticScore    *int
	ReviewScoreDesc    string
	ReviewsTotal       int
	ReviewsPositive    int
	ReviewPositivePct  *int
	HeaderImageURL     string
	Screenshots        []string
	InlineGIFs         []string
	MicrotrailerURL    string
	TrailerHLSURL      string
}

// StripHTML converts Steam HTML fragments into clean single-spaced plain text.
func StripHTML(raw string) string {
	if raw == "" {
		return ""
	}
	stripped := htmlTagRe.ReplaceAllString(raw, " ")
	unescaped := html.UnescapeString(stripped)
	return strings.TrimSpace(whitespaceRe.ReplaceAllString(unescaped, " "))
}

// ExtractInlineGIFURLs extracts deduplicated, SSRF-allowlisted Steam CDN GIF/animation URLs from store HTML.
func ExtractInlineGIFURLs(aboutHTML string) []string {
	if aboutHTML == "" {
		return []string{}
	}
	matches := inlineAnimURLRe.FindAllStringSubmatch(aboutHTML, -1)
	seen := make(map[string]struct{}, len(matches))
	urls := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		rawURL := strings.TrimSpace(html.UnescapeString(m[1]))
		safe := media.NormalizeSteamMediaURL(rawURL)
		if safe == "" {
			continue
		}
		if _, dup := seen[safe]; !dup {
			seen[safe] = struct{}{}
			urls = append(urls, safe)
		}
	}
	return urls
}

// ParseSupportedLanguages parses Steam supported_languages HTML into (clean, hasKoUI, hasKoSub, hasKoAudio).
func ParseSupportedLanguages(rawHTML string) (string, bool, bool, bool) {
	if rawHTML == "" {
		return "", false, false, false
	}
	hasKoAudio := koreanAudioRe.MatchString(rawHTML)
	clean := StripHTML(rawHTML)
	clean = strings.TrimSpace(langLegendRe.ReplaceAllString(clean, ""))
	hasKo := koreanAnyRe.MatchString(clean) || hasKoAudio
	return clean, hasKo, hasKo, hasKoAudio
}

// ParseReleaseDate parses Steam release dates from Unix timestamps or localized strings.
func ParseReleaseDate(raw any, comingSoon bool) *models.DateOnly {
	if comingSoon || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case int:
		return dateFromUnix(int64(v))
	case int64:
		return dateFromUnix(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return nil
		}
		return dateFromUnix(int64(v))
	}
	text := strings.TrimSpace(toString(raw))
	if text == "" {
		return nil
	}
	if m := koDateRe.FindStringSubmatch(text); len(m) == 4 {
		yr, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		dy, _ := strconv.Atoi(m[3])
		if yr >= MinReleaseYear && yr <= MaxReleaseYear && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
			t := time.Date(yr, time.Month(mo), dy, 0, 0, 0, 0, time.UTC)
			if t.Year() == yr && int(t.Month()) == mo && t.Day() == dy {
				return &models.DateOnly{Time: t}
			}
		}
		return nil
	}
	for _, layout := range enDateLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			if t.Year() < MinReleaseYear || t.Year() > MaxReleaseYear {
				return nil
			}
			d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			return &models.DateOnly{Time: d}
		}
	}
	return nil
}

func dateFromUnix(ts int64) *models.DateOnly {
	if ts <= 0 {
		return nil
	}
	t := time.Unix(ts, 0).UTC()
	if t.Year() < MinReleaseYear || t.Year() > MaxReleaseYear {
		return nil
	}
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return &models.DateOnly{Time: d}
}

// ComputeMedianPlaytime computes median playtime_forever (minutes) across reviews.
func ComputeMedianPlaytime(reviews []map[string]any) *int {
	samples := make([]int, 0, len(reviews))
	for _, item := range reviews {
		var rawVal any
		if v, ok := item["playtime_forever_min"]; ok && v != nil {
			rawVal = v
		} else if author, ok := item["author"].(map[string]any); ok {
			rawVal = author["playtime_forever"]
		}
		if mins, ok := toInt(rawVal); ok && mins > 0 {
			samples = append(samples, mins)
		}
	}
	if len(samples) == 0 {
		return nil
	}
	slices.Sort(samples)
	n := len(samples)
	var med int
	if n%2 == 1 {
		med = samples[n/2]
	} else {
		med = int(math.Round(float64(samples[n/2-1]+samples[n/2]) / 2.0))
	}
	return &med
}

// ParseDeckCompatibility maps Valve's Steam Deck compatibility report into (category, details).
func ParseDeckCompatibility(payload map[string]any) (string, map[string]any) {
	if payload == nil {
		return "unknown", map[string]any{}
	}
	results := payload
	if sub, ok := payload["results"].(map[string]any); ok {
		results = sub
	}
	catInt, _ := toInt(results["resolved_category"])
	category, ok := deckCategoryMap[catInt]
	if !ok {
		category = "unknown"
	}
	items := results["resolved_items"]
	if items == nil {
		items = []any{}
	}
	details := map[string]any{
		"resolved_category":   catInt,
		"resolved_items":      items,
		"recommended_runtime": toString(results["steam_deck_blog_url"]),
	}
	return category, details
}

// ParseStoreBrowseItem normalizes an IStoreBrowseService/GetItems item.
func ParseStoreBrowseItem(item map[string]any) (ParsedTitle, []TagWeight) {
	appid, _ := toInt64(item["appid"])
	if appid == 0 {
		appid, _ = toInt64(item["id"])
	}

	releaseInfo := asMap(item["release"])
	comingSoon := toBool(releaseInfo["is_coming_soon"])
	isEarlyAccess := toBool(releaseInfo["is_early_access"])
	releaseTS := releaseInfo["steam_release_date"]
	if releaseTS == nil {
		releaseTS = releaseInfo["original_release_date"]
	}

	bestOption := asMap(item["best_purchase_option"])
	isFree := toBool(item["is_free"])
	var priceCents *int
	if isFree {
		z := 0
		priceCents = &z
	}
	if p, ok := toInt(bestOption["final_price_in_cents"]); ok {
		priceCents = &p
	}

	reviewsBlock := asMap(item["reviews"])
	summary := asMap(reviewsBlock["summary_filtered"])
	if len(summary) == 0 {
		summary = asMap(reviewsBlock["summary_unfiltered"])
	}
	reviewsTotal, _ := toInt(summary["review_count"])
	var reviewPosPct *int
	if pct, ok := toInt(summary["percent_positive"]); ok {
		reviewPosPct = &pct
	}
	reviewsPositive := 0
	if reviewPosPct != nil && reviewsTotal > 0 {
		reviewsPositive = int(math.Round(float64(reviewsTotal) * (float64(*reviewPosPct) / 100.0)))
	}

	basic := asMap(item["basic_info"])
	developers := extractNamedList(basic["developers"])
	publishers := extractNamedList(basic["publishers"])

	assets := asMap(item["assets"])
	assetPrefix := strings.TrimSpace(toString(assets["asset_url_format"]))
	headerPath := strings.TrimSpace(toString(assets["header"]))
	headerURL := ""
	if headerPath != "" {
		if strings.HasPrefix(headerPath, "http") {
			headerURL = media.NormalizeSteamMediaURL(headerPath)
		} else if assetPrefix != "" && strings.Contains(assetPrefix, "${FILENAME}") {
			built := "https://shared.fastly.steamstatic.com/store_item_assets/" + strings.ReplaceAll(assetPrefix, "${FILENAME}", headerPath)
			headerURL = media.NormalizeSteamMediaURL(built)
		}
	}

	screenshots := make([]string, 0, 12)
	ssBlock := asMap(item["screenshots"])
	for _, listKey := range []string{"all_ages_screenshots", "mature_content_screenshots"} {
		for _, raw := range asSlice(ssBlock[listKey]) {
			ss := asMap(raw)
			fn := strings.TrimSpace(toString(ss["filename"]))
			if fn == "" {
				continue
			}
			cand := fn
			if !strings.HasPrefix(fn, "http") {
				cand = "https://shared.fastly.steamstatic.com/store_item_assets/" + strings.TrimLeft(fn, "/")
			}
			safe := media.NormalizeSteamMediaURL(cand)
			if safe != "" && !slices.Contains(screenshots, safe) {
				screenshots = append(screenshots, safe)
				if len(screenshots) >= 12 {
					break
				}
			}
		}
		if len(screenshots) >= 12 {
			break
		}
	}

	microURL := ""
	hlsURL := ""
	trailers := asMap(item["trailers"])
	highlights := asSlice(trailers["highlights"])
	if len(highlights) == 0 {
		highlights = asSlice(trailers["other_trailers"])
	}
	for _, rawTr := range highlights {
		tr := asMap(rawTr)
		if microURL == "" {
			for _, rawMT := range asSlice(tr["microtrailer"]) {
				mt := asMap(rawMT)
				fn := strings.TrimSpace(toString(mt["filename"]))
				if fn == "" {
					continue
				}
				cand := fn
				if !strings.HasPrefix(fn, "http") {
					cand = "https://video.fastly.steamstatic.com/store_trailers/" + strings.TrimLeft(fn, "/")
				}
				if safe := media.NormalizeSteamMediaURL(cand); safe != "" {
					microURL = safe
					break
				}
			}
		}
		if hlsURL == "" {
			if hls := strings.TrimSpace(toString(tr["hls_manifest"])); hls != "" {
				cand := hls
				if !strings.HasPrefix(hls, "http") {
					cand = "https://video.fastly.steamstatic.com/store_trailers/" + strings.TrimLeft(hls, "/")
				}
				hlsURL = media.NormalizeSteamMediaURL(cand)
			}
		}
		if microURL != "" && hlsURL != "" {
			break
		}
	}

	tagPairs := make([]TagWeight, 0)
	for _, rawTag := range asSlice(item["tags"]) {
		tm := asMap(rawTag)
		if tid, ok := toInt(tm["tagid"]); ok {
			w, _ := toInt(tm["weight"])
			tagPairs = append(tagPairs, TagWeight{TagID: tid, Weight: w})
		}
	}

	curr := strings.ToUpper(strings.TrimSpace(toString(bestOption["currency_code"])))
	if len(curr) > 8 {
		curr = curr[:8]
	}

	return ParsedTitle{
		AppID:             appid,
		Name:              strings.TrimSpace(toString(item["name"])),
		ShortDescription:  StripHTML(toString(basic["short_description"])),
		ReleaseDate:       ParseReleaseDate(releaseTS, comingSoon),
		IsEarlyAccess:     isEarlyAccess,
		IsComingSoon:      comingSoon,
		IsFree:            isFree,
		PriceCents:        priceCents,
		Currency:          curr,
		Developers:        developers,
		Publishers:        publishers,
		ReviewScoreDesc:   strings.TrimSpace(toString(summary["review_score_label"])),
		ReviewsTotal:      reviewsTotal,
		ReviewsPositive:   reviewsPositive,
		ReviewPositivePct: reviewPosPct,
		HeaderImageURL:    headerURL,
		Screenshots:       screenshots,
		MicrotrailerURL:   microURL,
		TrailerHLSURL:     hlsURL,
	}, tagPairs
}

// ParseAppDetails extracts normalized Title fields and RelatedApp rows from EN+KO appdetails payloads.
func ParseAppDetails(appid int64, enData, koData map[string]any) (ParsedTitle, []models.RelatedApp) {
	en := enData
	if en == nil {
		en = map[string]any{}
	}
	ko := koData
	if ko == nil {
		ko = map[string]any{}
	}

	aboutRaw := toString(en["about_the_game"])
	if aboutRaw == "" {
		aboutRaw = toString(en["detailed_description"])
	}
	inlineGIFs := ExtractInlineGIFURLs(aboutRaw)
	for _, g := range ExtractInlineGIFURLs(toString(ko["about_the_game"])) {
		if !slices.Contains(inlineGIFs, g) {
			inlineGIFs = append(inlineGIFs, g)
		}
	}
	if len(inlineGIFs) > 8 {
		inlineGIFs = inlineGIFs[:8]
	}

	supportedClean, hasKoUI, hasKoSub, hasKoAudio := ParseSupportedLanguages(toString(en["supported_languages"]))

	genres := make([]string, 0)
	isEarlyAccess := false
	for _, rawG := range asSlice(en["genres"]) {
		gm := asMap(rawG)
		desc := strings.TrimSpace(toString(gm["description"]))
		if desc != "" {
			genres = append(genres, desc)
			if strings.EqualFold(desc, "early access") {
				isEarlyAccess = true
			}
		}
	}

	categories := make([]string, 0)
	for _, rawC := range asSlice(en["categories"]) {
		cm := asMap(rawC)
		desc := strings.TrimSpace(toString(cm["description"]))
		if desc != "" {
			categories = append(categories, desc)
		}
	}

	releaseBlock := asMap(en["release_date"])
	comingSoon := toBool(releaseBlock["coming_soon"])
	releaseDate := ParseReleaseDate(releaseBlock["date"], comingSoon)

	isFree := toBool(en["is_free"])
	var priceCents *int
	if isFree {
		z := 0
		priceCents = &z
	}
	currency := ""
	if po := asMap(en["price_overview"]); len(po) > 0 {
		if p, ok := toInt(po["final"]); ok {
			priceCents = &p
		}
		currency = strings.ToUpper(strings.TrimSpace(toString(po["currency"])))
		if len(currency) > 8 {
			currency = currency[:8]
		}
	}

	var metacritic *int
	if mc := asMap(en["metacritic"]); len(mc) > 0 {
		if sc, ok := toInt(mc["score"]); ok {
			metacritic = &sc
		}
	}

	headerURL := media.NormalizeSteamMediaURL(toString(en["header_image"]))
	screenshots := make([]string, 0, 12)
	for _, rawSS := range asSlice(en["screenshots"]) {
		ss := asMap(rawSS)
		cand := toString(ss["path_full"])
		if cand == "" {
			cand = toString(ss["path_thumbnail"])
		}
		safe := media.NormalizeSteamMediaURL(cand)
		if safe != "" && !slices.Contains(screenshots, safe) {
			screenshots = append(screenshots, safe)
			if len(screenshots) >= 12 {
				break
			}
		}
	}

	microURL := ""
	hlsURL := ""
	for _, rawM := range asSlice(en["movies"]) {
		mv := asMap(rawM)
		if hlsURL == "" {
			hlsURL = media.NormalizeSteamMediaURL(toString(mv["hls_h264"]))
		}
		if microURL == "" {
			mp4 := asMap(mv["mp4"])
			webm := asMap(mv["webm"])
			for _, cand := range []string{toString(mp4["480"]), toString(mp4["max"]), toString(webm["480"]), toString(webm["max"])} {
				if safe := media.NormalizeSteamMediaURL(cand); safe != "" {
					microURL = safe
					break
				}
			}
		}
		if microURL != "" && hlsURL != "" {
			break
		}
	}

	related := make([]models.RelatedApp, 0)
	seenRelated := make(map[int64]struct{})
	addRelated := func(id int64, appType, name string) {
		if len(related) >= MaxRelatedApps || id <= 0 || id == appid {
			return
		}
		if _, dup := seenRelated[id]; dup {
			return
		}
		seenRelated[id] = struct{}{}
		related = append(related, models.RelatedApp{
			AppID:       id,
			ParentAppID: appid,
			AppType:     appType,
			Name:        strings.TrimSpace(name),
		})
	}

	for _, rawDemo := range asSlice(en["demos"]) {
		dm := asMap(rawDemo)
		if id, ok := toInt64(dm["appid"]); ok {
			addRelated(id, "demo", toString(dm["description"]))
		}
	}
	for _, rawDLC := range asSlice(en["dlc"]) {
		if id, ok := toInt64(rawDLC); ok {
			addRelated(id, "dlc", "")
		}
	}
	for _, rawOST := range asSlice(en["soundtracks"]) {
		om := asMap(rawOST)
		if id, ok := toInt64(om["appid"]); ok {
			addRelated(id, "soundtrack", toString(om["name"]))
		}
	}

	name := strings.TrimSpace(toString(en["name"]))
	if name == "" {
		name = strings.TrimSpace(toString(ko["name"]))
	}
	aboutClean := StripHTML(aboutRaw)
	if len([]rune(aboutClean)) > 8000 {
		aboutClean = string([]rune(aboutClean)[:8000])
	}

	return ParsedTitle{
		AppID:              appid,
		Name:               name,
		NameKO:             strings.TrimSpace(toString(ko["name"])),
		ShortDescription:   StripHTML(toString(en["short_description"])),
		ShortDescriptionKO: StripHTML(toString(ko["short_description"])),
		AboutTheGame:       aboutClean,
		ReleaseDate:        releaseDate,
		IsEarlyAccess:      isEarlyAccess,
		IsComingSoon:       comingSoon,
		IsFree:             isFree,
		PriceCents:         priceCents,
		Currency:           currency,
		Developers:         extractStringList(en["developers"]),
		Publishers:         extractStringList(en["publishers"]),
		Genres:             genres,
		Categories:         categories,
		SupportedLanguages: supportedClean,
		HasKoreanUI:        hasKoUI,
		HasKoreanSubtitles: hasKoSub,
		HasKoreanAudio:     hasKoAudio,
		MetacriticScore:    metacritic,
		HeaderImageURL:     headerURL,
		Screenshots:        screenshots,
		InlineGIFs:         inlineGIFs,
		MicrotrailerURL:    microURL,
		TrailerHLSURL:      hlsURL,
	}, related
}

// BuildFTSText assembles plain searchable text for PostgreSQL to_tsvector('simple', ...).
func BuildFTSText(t ParsedTitle, tagNames []string) string {
	parts := []string{
		t.Name,
		t.NameKO,
		t.ShortDescription,
		t.ShortDescriptionKO,
		strings.Join(t.Developers, " "),
		strings.Join(t.Publishers, " "),
		strings.Join(t.Genres, " "),
		strings.Join(tagNames, " "),
	}
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	joined := strings.Join(nonEmpty, " ")
	if len([]rune(joined)) > 16_000 {
		return string([]rune(joined)[:16_000])
	}
	return joined
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func toString(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	case int, int32, int64, uint, uint32, uint64, float32, float64, bool:
		return fmt.Sprint(s)
	default:
		return ""
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func toBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

func toInt(v any) (int, bool) {
	i64, ok := toInt64(v)
	return int(i64), ok
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int64(n), true
	case string:
		p, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return p, err == nil
	default:
		return 0, false
	}
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil || math.IsNaN(p) || math.IsInf(p, 0) {
			return 0, false
		}
		return p, true
	default:
		return 0, false
	}
}

func extractNamedList(v any) []string {
	raw := asSlice(v)
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		m := asMap(entry)
		if name := strings.TrimSpace(toString(m["name"])); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func extractStringList(v any) []string {
	raw := asSlice(v)
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		if s := strings.TrimSpace(toString(entry)); s != "" {
			out = append(out, s)
		}
	}
	return out
}
