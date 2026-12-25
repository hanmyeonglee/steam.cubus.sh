package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pgvector/pgvector-go"
	"golang.org/x/sync/singleflight"

	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
)

const (
	DefaultRRFK                = 60
	ChannelCandidateLimit      = 200
	DefaultCandidateLimit      = 100
	MaxSearchLimit             = 100
	MaxSearchOffset            = 5000
	ExactFilterProbeThreshold  = 4000
	defaultEmbedPhaseTimeout   = 8 * time.Second
	defaultFilterProbeTimeout  = 500 * time.Millisecond
	defaultCatalogStatsTTL     = 15 * time.Second
	defaultCatalogStatsTimeout = 15 * time.Second
)

const (
	hnswCapsUnknown int32 = 0
	hnswCapsFull    int32 = 1 // ef_search + iterative_scan + max_scan_tuples
	hnswCapsEFOnly  int32 = 2 // ef_search only (older pgvector)
	hnswCapsNone    int32 = 3 // none supported
)

// SearchTrace captures optional phase timings attached to a search context for structured logs.
type SearchTrace struct {
	FilterMode string // "none", "browse", "exact_empty", "exact", "hnsw"
	FilterHits int    // >= 0 when filter probe ran, -1 otherwise
	GPUMS      int64
	ProbeMS    int64
	DBMS       int64
}

type searchTraceKey struct{}

// WithSearchTrace attaches a SearchTrace to ctx so SearchTitles can populate phase timings.
func WithSearchTrace(ctx context.Context, trace *SearchTrace) context.Context {
	if trace == nil {
		return ctx
	}
	trace.FilterHits = -1
	return context.WithValue(ctx, searchTraceKey{}, trace)
}

func searchTraceFromContext(ctx context.Context) *SearchTrace {
	t, _ := ctx.Value(searchTraceKey{}).(*SearchTrace)
	return t
}

var (
	validAliasRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	likeEscaper  = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
)

// RankedItem represents one fused item returned by ReciprocalRankFusion.
type RankedItem struct {
	AppID        int64
	RRFScore     float64
	ChannelRanks map[string]int
}

// EscapeLike escapes backslash first, then SQL LIKE wildcards % and _.
func EscapeLike(value string) string {
	return "%" + likeEscaper.Replace(value) + "%"
}

// ReciprocalRankFusion fuses independent ranked appid lists deterministically.
func ReciprocalRankFusion(rankedLists map[string][]int64, k int, weights map[string]float64) ([]RankedItem, error) {
	if k <= 0 {
		return nil, errors.New("RRF constant k must be > 0")
	}

	totalEntries := 0
	for _, appids := range rankedLists {
		totalEntries += len(appids)
	}
	numChannels := len(rankedLists)
	scores := make(map[int64]float64, totalEntries)
	ranksByApp := make(map[int64]map[string]int, totalEntries)

	for channel, appids := range rankedLists {
		weight := 1.0
		if weights != nil {
			if w, ok := weights[channel]; ok {
				weight = w
			}
		}
		if math.IsNaN(weight) || math.IsInf(weight, 0) || weight <= 0 {
			continue
		}
		seen := make(map[int64]struct{}, len(appids))
		rank := 0
		for _, appid := range appids {
			if _, dup := seen[appid]; dup {
				continue
			}
			seen[appid] = struct{}{}
			rank++
			scores[appid] += weight / float64(k+rank)
			if ranksByApp[appid] == nil {
				ranksByApp[appid] = make(map[string]int, numChannels)
			}
			ranksByApp[appid][channel] = rank
		}
	}

	out := make([]RankedItem, 0, len(scores))
	for appid, score := range scores {
		out = append(out, RankedItem{
			AppID:        appid,
			RRFScore:     score,
			ChannelRanks: ranksByApp[appid],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RRFScore != out[j].RRFScore {
			return out[i].RRFScore > out[j].RRFScore
		}
		return out[i].AppID < out[j].AppID
	})
	return out, nil
}

// BuildFilterClauses constructs strictly parameterized SQL WHERE clauses ($1, $2, ...) for SearchFilters.
func BuildFilterClauses(filters *models.SearchFilters, alias string, startArg int) ([]string, []any, error) {
	if !validAliasRe.MatchString(alias) {
		return nil, nil, fmt.Errorf("invalid SQL table alias %q", alias)
	}
	if filters == nil {
		return nil, nil, nil
	}
	if startArg < 1 {
		startArg = 1
	}

	var clauses []string
	var params []any
	nextParam := func(v any) string {
		params = append(params, v)
		p := fmt.Sprintf("$%d", startArg+len(params)-1)
		return p
	}

	if len(filters.Tags) > 0 {
		lowerTags := make([]string, len(filters.Tags))
		for i, t := range filters.Tags {
			lowerTags[i] = strings.ToLower(t)
		}
		p := nextParam(lowerTags)
		clauses = append(clauses, fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM title_tags tt
			JOIN tags tg ON tg.tag_id = tt.tag_id
			WHERE tt.appid = %s.appid
			  AND (LOWER(tg.name_en) = ANY(%s) OR LOWER(tg.name_ko) = ANY(%s))
		)`, alias, p, p))
	}

	if filters.HasKoreanSubtitles != nil {
		p := nextParam(*filters.HasKoreanSubtitles)
		clauses = append(clauses, fmt.Sprintf("%s.has_korean_subtitles = %s", alias, p))
	}
	if filters.HasKoreanAudio != nil {
		p := nextParam(*filters.HasKoreanAudio)
		clauses = append(clauses, fmt.Sprintf("%s.has_korean_audio = %s", alias, p))
	}
	if filters.MinPlaytimeHours != nil {
		p := nextParam(int(math.Round(*filters.MinPlaytimeHours * 60)))
		clauses = append(clauses, fmt.Sprintf("%s.median_playtime_minutes IS NOT NULL AND %s.median_playtime_minutes >= %s", alias, alias, p))
	}
	if filters.MaxPlaytimeHours != nil {
		p := nextParam(int(math.Round(*filters.MaxPlaytimeHours * 60)))
		clauses = append(clauses, fmt.Sprintf("%s.median_playtime_minutes IS NOT NULL AND %s.median_playtime_minutes <= %s", alias, alias, p))
	}
	if filters.MinReviews != nil {
		p := nextParam(*filters.MinReviews)
		clauses = append(clauses, fmt.Sprintf("%s.reviews_total >= %s", alias, p))
	}
	if filters.MaxReviews != nil {
		p := nextParam(*filters.MaxReviews)
		clauses = append(clauses, fmt.Sprintf("%s.reviews_total <= %s", alias, p))
	}
	if filters.MinPositivePct != nil {
		p := nextParam(*filters.MinPositivePct)
		clauses = append(clauses, fmt.Sprintf("%s.review_positive_pct IS NOT NULL AND %s.review_positive_pct >= %s", alias, alias, p))
	}
	if filters.MaxPriceCents != nil {
		p := nextParam(*filters.MaxPriceCents)
		clauses = append(clauses, fmt.Sprintf("((%s.is_free = TRUE) OR (%s.price_cents IS NOT NULL AND %s.price_cents <= %s))", alias, alias, alias, p))
	}
	if filters.IsFree != nil {
		p := nextParam(*filters.IsFree)
		clauses = append(clauses, fmt.Sprintf("%s.is_free = %s", alias, p))
	}
	if filters.DeckVerified != nil {
		if *filters.DeckVerified {
			clauses = append(clauses, fmt.Sprintf("%s.deck_category = 'verified'", alias))
		} else {
			clauses = append(clauses, fmt.Sprintf("%s.deck_category <> 'verified'", alias))
		}
	}
	if filters.HasDemo != nil {
		if *filters.HasDemo {
			clauses = append(clauses, fmt.Sprintf("EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = %s.appid AND ra.app_type = 'demo')", alias))
		} else {
			clauses = append(clauses, fmt.Sprintf("NOT EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = %s.appid AND ra.app_type = 'demo')", alias))
		}
	}
	if filters.HasOST != nil {
		if *filters.HasOST {
			clauses = append(clauses, fmt.Sprintf("EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = %s.appid AND ra.app_type = 'soundtrack')", alias))
		} else {
			clauses = append(clauses, fmt.Sprintf("NOT EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = %s.appid AND ra.app_type = 'soundtrack')", alias))
		}
	}
	if filters.ReleaseAfter != nil && !filters.ReleaseAfter.Time.IsZero() {
		p := nextParam(filters.ReleaseAfter.Time)
		clauses = append(clauses, fmt.Sprintf("%s.release_date IS NOT NULL AND %s.release_date >= %s", alias, alias, p))
	}
	if filters.ReleaseBefore != nil && !filters.ReleaseBefore.Time.IsZero() {
		p := nextParam(filters.ReleaseBefore.Time)
		clauses = append(clauses, fmt.Sprintf("%s.release_date IS NOT NULL AND %s.release_date <= %s", alias, alias, p))
	}
	if filters.ExcludeEarlyAccess {
		clauses = append(clauses, fmt.Sprintf("NOT %s.is_early_access", alias))
	}
	if filters.ExcludeComingSoon {
		clauses = append(clauses, fmt.Sprintf("NOT %s.is_coming_soon", alias))
	}

	return clauses, params, nil
}

const titleSummarySelectCols = `
	t.appid, t.name, t.name_ko, t.short_description, t.short_description_ko,
	t.release_date, t.is_early_access, t.is_coming_soon, t.is_free,
	t.price_cents, t.currency, t.developers, t.publishers, t.genres,
	t.has_korean_ui, t.has_korean_subtitles, t.has_korean_audio,
	t.metacritic_score, t.review_score_desc, t.reviews_total, t.reviews_positive,
	t.review_positive_pct, t.median_playtime_minutes, t.deck_category, t.header_image_url,
	EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = t.appid AND ra.app_type = 'demo') AS has_demo,
	EXISTS (SELECT 1 FROM related_apps ra WHERE ra.parent_appid = t.appid AND ra.app_type = 'soundtrack') AS has_ost,
	COALESCE(
		(
			SELECT ARRAY_AGG(tg.name_en ORDER BY tt.weight DESC)
			FROM title_tags tt
			JOIN tags tg ON tg.tag_id = tt.tag_id
			WHERE tt.appid = t.appid
		),
		ARRAY[]::text[]
	) AS tag_names
`

// HybridSQLParams holds the inputs for BuildHybridSearchSQL.
// Binary HalfVector fields take precedence over legacy *VecLiteral strings when set.
type HybridSQLParams struct {
	TextQuery        string
	TextVec          *pgvector.HalfVector
	VisualVec        *pgvector.HalfVector
	AudioVec         *pgvector.HalfVector
	TextVecLiteral   string
	VisualVecLiteral string
	AudioVecLiteral  string
	Filters          *models.SearchFilters
	FilteredAppIDs   []int64
	Limit            int
	Offset           int
	RRFK             int
	CandidateLimit   int
}

func resolveHalfvecParam(vec *pgvector.HalfVector, literal string) (any, bool) {
	if vec != nil && len(vec.Slice()) > 0 {
		return *vec, true
	}
	if literal != "" {
		return literal, true
	}
	return nil, false
}

// BuildHybridSearchSQL builds the single-SQL hybrid RRF + FTS + HNSW/exact halfvec query.
func BuildHybridSearchSQL(in HybridSQLParams) (string, []any, []string, error) {
	if in.RRFK <= 0 {
		in.RRFK = DefaultRRFK
	}
	if in.CandidateLimit <= 0 {
		in.CandidateLimit = DefaultCandidateLimit
	}

	useExactIDs := len(in.FilteredAppIDs) > 0
	var (
		filterClauses []string
		params        []any
		err           error
		pExactIDs     string
	)
	if !useExactIDs {
		filterClauses, params, err = BuildFilterClauses(in.Filters, "t", 1)
		if err != nil {
			return "", nil, nil, err
		}
	}
	nextParam := func(v any) string {
		params = append(params, v)
		return fmt.Sprintf("$%d", len(params))
	}
	if useExactIDs {
		pExactIDs = nextParam(in.FilteredAppIDs)
	}

	hasFilters := len(filterClauses) > 0
	whereSQL := ""
	if hasFilters {
		whereSQL = "WHERE " + strings.Join(filterClauses, " AND ")
	}

	activeChannels := make([]string, 0, 4)
	var ctes []string
	if hasFilters && !useExactIDs {
		// Prevent PG 12+ multi-reference CTE auto-materialization from defeating HNSW index scans.
		ctes = append(ctes, fmt.Sprintf("filtered_titles AS NOT MATERIALIZED (SELECT t.appid FROM titles t %s)", whereSQL))
	}
	var unionParts []string

	if in.TextQuery != "" {
		activeChannels = append(activeChannels, "fts")
		pQuery := nextParam(in.TextQuery)
		pLike := nextParam(EscapeLike(in.TextQuery))
		pCand := nextParam(in.CandidateLimit)
		joinFilter := ""
		exactPred := ""
		if useExactIDs {
			exactPred = fmt.Sprintf("t.appid = ANY(%s::bigint[]) AND (", pExactIDs)
		} else if hasFilters {
			joinFilter = "JOIN filtered_titles ft ON ft.appid = t.appid"
		}
		exactClose := ""
		if useExactIDs {
			exactClose = ")"
		}
		ctes = append(ctes, fmt.Sprintf(`
			fts_scored AS (
				SELECT t.appid,
				       (
				           ts_rank_cd(t.fts, websearch_to_tsquery('simple', %s))
				           + GREATEST(similarity(t.name, %s), similarity(t.name_ko, %s))
				       ) AS score,
				       t.reviews_total
				FROM titles t
				%s
				WHERE %st.fts @@ websearch_to_tsquery('simple', %s)
				   OR t.name ILIKE %s ESCAPE '\'
				   OR t.name_ko ILIKE %s ESCAPE '\'%s
				ORDER BY score DESC, t.reviews_total DESC, t.appid ASC
				LIMIT %s
			),
			fts_ranks AS (
				SELECT appid,
				       ROW_NUMBER() OVER (ORDER BY score DESC, reviews_total DESC, appid ASC) AS rnk
				FROM fts_scored
				ORDER BY rnk ASC
			)
		`, pQuery, pQuery, pQuery, joinFilter, exactPred, pQuery, pLike, pLike, exactClose, pCand))
		unionParts = append(unionParts, "SELECT appid, 'fts' AS channel, rnk FROM fts_ranks")
	}

	if textParam, ok := resolveHalfvecParam(in.TextVec, in.TextVecLiteral); ok {
		activeChannels = append(activeChannels, "text")
		pVec := nextParam(textParam)
		pCand := nextParam(in.CandidateLimit)
		if useExactIDs {
			ctes = append(ctes, fmt.Sprintf(`
				text_vec_nearest AS (
					SELECT e.appid,
					       (e.embedding <=> %s::halfvec) AS dist
					FROM title_embeddings_text e
					WHERE e.appid = ANY(%s::bigint[])
					ORDER BY (e.embedding <=> %s::halfvec) + 0 ASC, e.appid ASC
					LIMIT %s
				),
				text_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY dist ASC, appid ASC) AS rnk
					FROM text_vec_nearest
				)
			`, pVec, pExactIDs, pVec, pCand))
		} else {
			joinFilter := ""
			if hasFilters {
				joinFilter = "JOIN filtered_titles ft ON ft.appid = e.appid"
			}
			ctes = append(ctes, fmt.Sprintf(`
				text_vec_nearest AS (
					SELECT e.appid,
					       (e.embedding <=> %s::halfvec) AS dist
					FROM title_embeddings_text e
					%s
					ORDER BY e.embedding <=> %s::halfvec ASC
					LIMIT %s
				),
				text_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY dist ASC, appid ASC) AS rnk
					FROM text_vec_nearest
				)
			`, pVec, joinFilter, pVec, pCand))
		}
		unionParts = append(unionParts, "SELECT appid, 'text' AS channel, rnk FROM text_vec_ranks")
	}

	if visualParam, ok := resolveHalfvecParam(in.VisualVec, in.VisualVecLiteral); ok {
		activeChannels = append(activeChannels, "visual")
		pVec := nextParam(visualParam)
		if useExactIDs {
			pCand := nextParam(in.CandidateLimit)
			ctes = append(ctes, fmt.Sprintf(`
				visual_best AS (
					SELECT v.appid,
					       MIN(v.embedding <=> %s::halfvec) AS best_dist
					FROM title_embeddings_visual v
					WHERE v.appid = ANY(%s::bigint[])
					GROUP BY v.appid
					ORDER BY best_dist ASC, v.appid ASC
					LIMIT %s
				),
				visual_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY best_dist ASC, appid ASC) AS rnk
					FROM visual_best
				)
			`, pVec, pExactIDs, pCand))
		} else {
			pFrameLim := nextParam(in.CandidateLimit * 2)
			pCand := nextParam(in.CandidateLimit)
			joinFilter := ""
			if hasFilters {
				joinFilter = "JOIN filtered_titles ft ON ft.appid = v.appid"
			}
			ctes = append(ctes, fmt.Sprintf(`
				visual_nearest_frames AS (
					SELECT v.appid,
					       (v.embedding <=> %s::halfvec) AS dist
					FROM title_embeddings_visual v
					%s
					ORDER BY v.embedding <=> %s::halfvec ASC
					LIMIT %s
				),
				visual_best AS (
					SELECT appid, MIN(dist) AS best_dist
					FROM visual_nearest_frames
					GROUP BY appid
					ORDER BY best_dist ASC, appid ASC
					LIMIT %s
				),
				visual_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY best_dist ASC, appid ASC) AS rnk
					FROM visual_best
				)
			`, pVec, joinFilter, pVec, pFrameLim, pCand))
		}
		unionParts = append(unionParts, "SELECT appid, 'visual' AS channel, rnk FROM visual_vec_ranks")
	}

	if audioParam, ok := resolveHalfvecParam(in.AudioVec, in.AudioVecLiteral); ok {
		activeChannels = append(activeChannels, "audio")
		pVec := nextParam(audioParam)
		pCand := nextParam(in.CandidateLimit)
		if useExactIDs {
			ctes = append(ctes, fmt.Sprintf(`
				audio_vec_nearest AS (
					SELECT a.appid,
					       (a.embedding <=> %s::halfvec) AS dist
					FROM title_embeddings_audio a
					WHERE a.appid = ANY(%s::bigint[])
					ORDER BY (a.embedding <=> %s::halfvec) + 0 ASC, a.appid ASC
					LIMIT %s
				),
				audio_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY dist ASC, appid ASC) AS rnk
					FROM audio_vec_nearest
				)
			`, pVec, pExactIDs, pVec, pCand))
		} else {
			joinFilter := ""
			if hasFilters {
				joinFilter = "JOIN filtered_titles ft ON ft.appid = a.appid"
			}
			ctes = append(ctes, fmt.Sprintf(`
				audio_vec_nearest AS (
					SELECT a.appid,
					       (a.embedding <=> %s::halfvec) AS dist
					FROM title_embeddings_audio a
					%s
					ORDER BY a.embedding <=> %s::halfvec ASC
					LIMIT %s
				),
				audio_vec_ranks AS (
					SELECT appid,
					       ROW_NUMBER() OVER (ORDER BY dist ASC, appid ASC) AS rnk
					FROM audio_vec_nearest
				)
			`, pVec, joinFilter, pVec, pCand))
		}
		unionParts = append(unionParts, "SELECT appid, 'audio' AS channel, rnk FROM audio_vec_ranks")
	}

	if len(unionParts) == 0 {
		pLim := nextParam(in.Limit)
		pOff := nextParam(in.Offset)
		if !hasFilters && !useExactIDs {
			sql := fmt.Sprintf(`
				WITH page AS (
					SELECT t.appid
					FROM titles t
					ORDER BY t.reviews_total DESC, t.review_positive_pct DESC NULLS LAST, t.appid ASC
					LIMIT %s OFFSET %s
				)
				SELECT %s,
				       0.0::double precision AS rrf_score,
				       '{}'::jsonb AS channel_ranks,
				       COALESCE(
				           NULLIF((SELECT reltuples::bigint FROM pg_class WHERE oid = 'titles'::regclass AND reltuples > 0), 0),
				           (SELECT COUNT(*) FROM titles)
				       )::int AS total_matches
				FROM page p
				JOIN titles t ON t.appid = p.appid
				ORDER BY t.reviews_total DESC, t.review_positive_pct DESC NULLS LAST, t.appid ASC
			`, pLim, pOff, titleSummarySelectCols)
			return sql, params, activeChannels, nil
		}
		browseWhere := whereSQL
		if useExactIDs {
			browseWhere = fmt.Sprintf("WHERE t.appid = ANY(%s::bigint[])", pExactIDs)
		}
		sql := fmt.Sprintf(`
			WITH filtered_ids AS (
				SELECT t.appid, t.reviews_total, t.review_positive_pct
				FROM titles t
				%s
			),
			total_cnt AS (
				SELECT COUNT(*)::int AS cnt FROM filtered_ids
			),
			page AS (
				SELECT appid
				FROM filtered_ids
				ORDER BY reviews_total DESC, review_positive_pct DESC NULLS LAST, appid ASC
				LIMIT %s OFFSET %s
			)
			SELECT %s,
			       0.0::double precision AS rrf_score,
			       '{}'::jsonb AS channel_ranks,
			       (SELECT cnt FROM total_cnt) AS total_matches
			FROM page p
			JOIN titles t ON t.appid = p.appid
			ORDER BY t.reviews_total DESC, t.review_positive_pct DESC NULLS LAST, t.appid ASC
		`, browseWhere, pLim, pOff, titleSummarySelectCols)
		return sql, params, activeChannels, nil
	}

	pK := nextParam(in.RRFK)
	ctes = append(ctes, fmt.Sprintf(`
		all_ranks AS (
			%s
		),
		fused AS (
			SELECT appid,
			       SUM(1.0 / (%s + rnk))::double precision AS rrf_score,
			       jsonb_object_agg(channel, rnk) AS channel_ranks
			FROM all_ranks
			GROUP BY appid
		)
	`, strings.Join(unionParts, " UNION ALL "), pK))

	pLim := nextParam(in.Limit)
	pOff := nextParam(in.Offset)
	ctes = append(ctes, fmt.Sprintf(`
		page AS (
			SELECT f.appid,
			       f.rrf_score,
			       f.channel_ranks,
			       COUNT(*) OVER () AS total_matches
			FROM fused f
			JOIN titles t ON t.appid = f.appid
			ORDER BY f.rrf_score DESC, t.reviews_total DESC, t.appid ASC
			LIMIT %s OFFSET %s
		)
	`, pLim, pOff))
	sql := fmt.Sprintf(`
		WITH %s
		SELECT %s,
		       p.rrf_score,
		       p.channel_ranks,
		       p.total_matches
		FROM page p
		JOIN titles t ON t.appid = p.appid
		ORDER BY p.rrf_score DESC, t.reviews_total DESC, t.appid ASC
	`, strings.Join(ctes, ", "), titleSummarySelectCols)
	return sql, params, activeChannels, nil
}

// SearchParams configures a SearchTitles call.
type SearchParams struct {
	TextQuery   string
	VisualQuery string
	AudioQuery  string
	Filters     *models.SearchFilters
	Limit       int
	Offset      int
}

// Engine defines the high-level search & catalog service contract consumed by web, mcp, and admin.
type Engine interface {
	SearchTitles(ctx context.Context, params SearchParams) (models.SearchResult, error)
	FindSimilarTitles(ctx context.Context, appidOrTitle string, channels []string, includeValveGraph bool, limit int) (*models.SimilarResult, error)
	GetTitleDetails(ctx context.Context, appid int64) (*models.TitleDetails, error)
	GetTitleVisualURLs(ctx context.Context, appid int64, maxImages int) ([]models.VisualAsset, error)
	GetCatalogStats(ctx context.Context, crawlerStatus models.CrawlerStatus, embedderStatus models.EmbedderStatus) (models.CatalogStats, error)
}

type catalogStatsSnapshot struct {
	stats      models.CatalogStats
	dbLast429  *time.Time
	dbTotal429 int
}

// Service implements Engine backed by PostgreSQL + pgvector and centralized gpu-worker.
type Service struct {
	db       *db.Database
	gpu      gpuclient.Embedder
	rrfK     int
	vecCache *vectorCache
	hnswCaps atomic.Int32

	statsMu      sync.RWMutex
	statsSnap    catalogStatsSnapshot
	statsExpires time.Time
	statsGroup   singleflight.Group
	statsTTL     time.Duration
	statsLoader  func(context.Context) (catalogStatsSnapshot, error)

	embedTimeout time.Duration
	probeTimeout time.Duration
	nowFn        func() time.Time
}

func NewService(database *db.Database, gpu gpuclient.Embedder) *Service {
	return &Service{
		db:           database,
		gpu:          gpu,
		rrfK:         DefaultRRFK,
		vecCache:     newVectorCache(defaultVectorCacheCapacity),
		statsTTL:     defaultCatalogStatsTTL,
		embedTimeout: defaultEmbedPhaseTimeout,
		probeTimeout: defaultFilterProbeTimeout,
		nowFn:        time.Now,
	}
}

func (s *Service) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Service) getEmbedTimeout() time.Duration {
	if s.embedTimeout > 0 {
		return s.embedTimeout
	}
	return defaultEmbedPhaseTimeout
}

func (s *Service) getProbeTimeout() time.Duration {
	if s.probeTimeout > 0 {
		return s.probeTimeout
	}
	return defaultFilterProbeTimeout
}

func (s *Service) getStatsTTL() time.Duration {
	if s.statsTTL > 0 {
		return s.statsTTL
	}
	return defaultCatalogStatsTTL
}

type hnswExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func (s *Service) configureHNSWSearch(ctx context.Context, tx hnswExecer, hasFilters bool, efSearch int) {
	if efSearch <= 0 && !hasFilters {
		return
	}

	switch s.hnswCaps.Load() {
	case hnswCapsFull:
		if hasFilters && efSearch > 0 {
			_, _ = tx.Exec(ctx,
				"SELECT set_config('hnsw.ef_search', $1, true), set_config('hnsw.iterative_scan', 'relaxed_order', true), set_config('hnsw.max_scan_tuples', '20000', true)",
				strconv.Itoa(efSearch),
			)
		} else if efSearch > 0 {
			_, _ = tx.Exec(ctx, "SELECT set_config('hnsw.ef_search', $1, true)", strconv.Itoa(efSearch))
		} else {
			_, _ = tx.Exec(ctx, "SELECT set_config('hnsw.iterative_scan', 'relaxed_order', true), set_config('hnsw.max_scan_tuples', '20000', true)")
		}
		return
	case hnswCapsEFOnly:
		if efSearch > 0 {
			_, _ = tx.Exec(ctx, "SELECT set_config('hnsw.ef_search', $1, true)", strconv.Itoa(efSearch))
		}
		return
	case hnswCapsNone:
		return
	}

	// One-time capability probe inside a single savepoint; subsequent calls use 1 round-trip with no savepoint.
	if _, err := tx.Exec(ctx, "SAVEPOINT sp_hnsw_probe"); err != nil {
		return
	}
	efVal := efSearch
	if efVal <= 0 {
		efVal = 40
	}
	iterMode := "off"
	if hasFilters {
		iterMode = "relaxed_order"
	}
	if _, err := tx.Exec(ctx,
		"SELECT set_config('hnsw.ef_search', $1, true), set_config('hnsw.iterative_scan', $2, true), set_config('hnsw.max_scan_tuples', '20000', true)",
		strconv.Itoa(efVal), iterMode,
	); err == nil {
		_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT sp_hnsw_probe")
		s.hnswCaps.Store(hnswCapsFull)
		return
	}

	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_hnsw_probe"); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('hnsw.ef_search', $1, true)", strconv.Itoa(efVal)); err == nil {
		_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT sp_hnsw_probe")
		if ctx.Err() == nil {
			s.hnswCaps.Store(hnswCapsEFOnly)
		}
		return
	}

	_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_hnsw_probe")
	_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT sp_hnsw_probe")
	if ctx.Err() == nil {
		s.hnswCaps.Store(hnswCapsNone)
	}
}

func (s *Service) embedQueryCached(
	ctx context.Context,
	channel, modelID, query string,
	dim int,
	embedFn func(context.Context, []string, gpuclient.Priority) ([][]float32, error),
) (pgvector.HalfVector, error) {
	normQuery := normalizeVectorCacheQuery(query)
	compute := func(c context.Context) (pgvector.HalfVector, error) {
		vecs, err := embedFn(c, []string{normQuery}, gpuclient.PriorityHigh)
		if err != nil {
			return pgvector.HalfVector{}, err
		}
		if len(vecs) == 0 {
			return pgvector.HalfVector{}, errors.New("gpu-worker returned empty vectors")
		}
		return db.NewHalfVector(vecs[0], dim)
	}
	if s.vecCache == nil {
		return compute(ctx)
	}
	return s.vecCache.getOrCompute(ctx, vectorCacheKey{
		channel: channel,
		modelID: modelID,
		query:   normQuery,
	}, compute)
}

func (s *Service) probeFilteredAppIDs(ctx context.Context, filterClauses []string, filterParams []any, maxRows int) ([]int64, error) {
	if len(filterClauses) == 0 || maxRows <= 0 {
		return nil, nil
	}
	params := make([]any, len(filterParams)+1)
	copy(params, filterParams)
	params[len(filterParams)] = maxRows
	sql := fmt.Sprintf(
		"SELECT t.appid FROM titles t WHERE %s LIMIT $%d",
		strings.Join(filterClauses, " AND "),
		len(params),
	)
	rows, err := s.db.Query(ctx, sql, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make([]int64, 0, min(maxRows, 256))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Service) SearchTitles(ctx context.Context, params SearchParams) (models.SearchResult, error) {
	trace := searchTraceFromContext(ctx)

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = max(1, min(limit, MaxSearchLimit))
	offset := max(0, min(params.Offset, MaxSearchOffset))

	tq := strings.TrimSpace(params.TextQuery)
	vq := strings.TrimSpace(params.VisualQuery)
	aq := strings.TrimSpace(params.AudioQuery)

	filterClauses, filterParams, err := BuildFilterClauses(params.Filters, "t", 1)
	if err != nil {
		return models.SearchResult{}, err
	}
	hasFilters := len(filterClauses) > 0

	var textVec, visualVec, audioVec *pgvector.HalfVector
	var warnings []string
	addWarning := func(w string) {
		if !slices.Contains(warnings, w) {
			warnings = append(warnings, w)
		}
	}

	wantsVector := tq != "" || vq != "" || aq != ""
	var (
		probedIDs []int64
		probeErr  error
		didProbe  bool
	)

	if wantsVector {
		gpuAvailable := s.gpu != nil && s.gpu.Available()
		if !gpuAvailable {
			addWarning("gpu_worker_unavailable")
		} else {
			embedCtx, cancelEmbed := context.WithTimeout(ctx, s.getEmbedTimeout())
			defer cancelEmbed()

			var (
				wg           sync.WaitGroup
				embedWG      sync.WaitGroup
				gpuElapsed   atomic.Int64
				probeElapsed atomic.Int64
				probeEmpty   atomic.Bool
				textWarn     bool
				visualWarn   bool
				audioWarn    bool
			)

			// Run selective-filter probe concurrently with GPU embedding so tight filters use exact scan and empty filters short-circuit.
			if hasFilters {
				didProbe = true
				wg.Add(1)
				go func() {
					defer wg.Done()
					t0 := time.Now()
					probeCtx, cancelProbe := context.WithTimeout(ctx, s.getProbeTimeout())
					ids, err := s.probeFilteredAppIDs(probeCtx, filterClauses, filterParams, ExactFilterProbeThreshold+1)
					cancelProbe()
					probeElapsed.Store(time.Since(t0).Milliseconds())
					probedIDs = ids
					probeErr = err
					if err == nil && len(ids) == 0 {
						probeEmpty.Store(true)
						cancelEmbed()
					}
				}()
			}

			gpuStart := time.Now()
			textModel, visualModel, audioModel := s.gpu.ModelIDs()
			if tq != "" {
				embedWG.Add(1)
				go func() {
					defer embedWG.Done()
					vec, err := s.embedQueryCached(embedCtx, "text", textModel, tq, db.TextEmbeddingDim, s.gpu.EmbedText)
					if err != nil {
						if !probeEmpty.Load() && ctx.Err() == nil {
							slog.Warn("text vector query degraded to FTS", "err", err)
							textWarn = true
						}
						return
					}
					textVec = &vec
				}()
			}
			if vq != "" {
				embedWG.Add(1)
				go func() {
					defer embedWG.Done()
					vec, err := s.embedQueryCached(embedCtx, "visual", visualModel, vq, db.VisualEmbeddingDim, s.gpu.EmbedImageText)
					if err != nil {
						if !probeEmpty.Load() && ctx.Err() == nil {
							slog.Warn("visual vector query unavailable", "err", err)
							visualWarn = true
						}
						return
					}
					visualVec = &vec
				}()
			}
			if aq != "" {
				embedWG.Add(1)
				go func() {
					defer embedWG.Done()
					vec, err := s.embedQueryCached(embedCtx, "audio", audioModel, aq, db.AudioEmbeddingDim, s.gpu.EmbedAudioText)
					if err != nil {
						if !probeEmpty.Load() && ctx.Err() == nil {
							slog.Warn("audio vector query unavailable", "err", err)
							audioWarn = true
						}
						return
					}
					audioVec = &vec
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				embedWG.Wait()
				gpuElapsed.Store(time.Since(gpuStart).Milliseconds())
			}()

			wg.Wait()
			if err := ctx.Err(); err != nil {
				return models.SearchResult{}, err
			}
			if trace != nil {
				trace.GPUMS = gpuElapsed.Load()
				trace.ProbeMS = probeElapsed.Load()
			}
			if didProbe && probeErr == nil {
				if trace != nil {
					trace.FilterHits = len(probedIDs)
				}
				if len(probedIDs) == 0 {
					if trace != nil {
						trace.FilterMode = "exact_empty"
					}
					return models.SearchResult{
						Hits:           []models.SearchHit{},
						Total:          0,
						Limit:          limit,
						Offset:         offset,
						ActiveChannels: []string{},
						Warnings:       warnings,
					}, nil
				}
			}
			if textWarn || visualWarn || audioWarn {
				addWarning("gpu_worker_unavailable")
			}
			if didProbe && probeErr != nil {
				slog.Warn("filtered appid probe failed; falling back to HNSW iterative scan", "err", probeErr)
			}
		}
	}

	// Visual/audio-only queries must not fall through to Browse mode when GPU embeddings are unavailable.
	if tq == "" && (vq != "" || aq != "") && textVec == nil && visualVec == nil && audioVec == nil {
		if trace != nil {
			trace.FilterMode = "gpu_unavailable"
		}
		return models.SearchResult{
			Hits:           []models.SearchHit{},
			Total:          0,
			Limit:          limit,
			Offset:         offset,
			ActiveChannels: []string{},
			Warnings:       warnings,
		}, nil
	}

	var exactIDs []int64
	if didProbe && probeErr == nil && len(probedIDs) > 0 && len(probedIDs) <= ExactFilterProbeThreshold {
		exactIDs = probedIDs
	}

	if trace != nil {
		switch {
		case !wantsVector:
			if hasFilters {
				trace.FilterMode = "browse"
			} else {
				trace.FilterMode = "none"
			}
		case len(exactIDs) > 0:
			trace.FilterMode = "exact"
		case hasFilters:
			trace.FilterMode = "hnsw"
		default:
			trace.FilterMode = "none"
		}
	}

	candidateLimit := max(DefaultCandidateLimit, min(ChannelCandidateLimit, (limit+offset)*2))
	sqlStr, sqlParams, activeChannels, err := BuildHybridSearchSQL(HybridSQLParams{
		TextQuery:      tq,
		TextVec:        textVec,
		VisualVec:      visualVec,
		AudioVec:       audioVec,
		Filters:        params.Filters,
		FilteredAppIDs: exactIDs,
		Limit:          limit,
		Offset:         offset,
		RRFK:           s.rrfK,
		CandidateLimit: candidateLimit,
	})
	if err != nil {
		return models.SearchResult{}, err
	}

	dbStart := time.Now()
	if trace != nil {
		defer func() {
			trace.DBMS = time.Since(dbStart).Milliseconds()
		}()
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return models.SearchResult{}, err
	}
	defer db.RollbackTx(ctx, tx)

	hasVisual := slices.Contains(activeChannels, "visual")
	hasVectorChan := slices.Contains(activeChannels, "text") || hasVisual || slices.Contains(activeChannels, "audio")
	if hasVectorChan && len(exactIDs) == 0 {
		efSearch := candidateLimit
		if hasVisual {
			efSearch = max(efSearch, candidateLimit*2)
		}
		s.configureHNSWSearch(ctx, tx, hasFilters, efSearch)
	}

	rows, err := tx.Query(ctx, sqlStr, sqlParams...)
	if err != nil {
		return models.SearchResult{}, err
	}
	hits := make([]models.SearchHit, 0)
	total := 0
	for rows.Next() {
		hit, totalMatches, err := scanSearchHitRow(rows)
		if err != nil {
			rows.Close()
			return models.SearchResult{}, err
		}
		total = totalMatches
		hits = append(hits, hit)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return models.SearchResult{}, err
	}

	if len(hits) == 0 && offset > 0 {
		countSQL, countParams, _, err := BuildHybridSearchSQL(HybridSQLParams{
			TextQuery:      tq,
			TextVec:        textVec,
			VisualVec:      visualVec,
			AudioVec:       audioVec,
			Filters:        params.Filters,
			FilteredAppIDs: exactIDs,
			Limit:          1,
			Offset:         0,
			RRFK:           s.rrfK,
			CandidateLimit: candidateLimit,
		})
		if err == nil {
			cRows, cErr := tx.Query(ctx, countSQL, countParams...)
			if cErr != nil {
				if ctx.Err() != nil {
					return models.SearchResult{}, cErr
				}
			} else {
				if cRows.Next() {
					_, totalMatches, scanErr := scanSearchHitRow(cRows)
					if scanErr == nil {
						total = totalMatches
					}
				}
				cRows.Close()
			}
		}
	}

	return models.SearchResult{
		Hits:           hits,
		Total:          total,
		Limit:          limit,
		Offset:         offset,
		ActiveChannels: activeChannels,
		Warnings:       warnings,
	}, nil
}

// resolveSeedTitleByNameSQL keeps WHERE purely trigram-indexable (ILIKE) while preserving exact-match ORDER BY priority.
const resolveSeedTitleByNameSQL = `
	SELECT ` + titleSummarySelectCols + `
	FROM titles t
	WHERE t.name ILIKE $2 ESCAPE '\'
	   OR t.name_ko ILIKE $2 ESCAPE '\'
	ORDER BY (LOWER(t.name) = LOWER($1) OR LOWER(t.name_ko) = LOWER($1)) DESC,
	         GREATEST(similarity(t.name, $1), similarity(t.name_ko, $1)) DESC,
	         t.reviews_total DESC
	LIMIT 1
`

func (s *Service) resolveSeedTitle(ctx context.Context, tx pgx.Tx, appidOrTitle string) (*models.TitleSummary, error) {
	cleaned := strings.TrimSpace(appidOrTitle)
	if cleaned == "" {
		return nil, nil
	}
	if seedID, err := strconv.ParseInt(cleaned, 10, 64); err == nil && seedID > 0 {
		row := tx.QueryRow(ctx,
			fmt.Sprintf("SELECT %s FROM titles t WHERE t.appid = $1", titleSummarySelectCols),
			seedID,
		)
		summary, err := scanTitleSummary(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &summary, nil
	}

	likePat := EscapeLike(cleaned)
	row := tx.QueryRow(ctx, resolveSeedTitleByNameSQL, cleaned, likePat)
	summary, err := scanTitleSummary(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &summary, nil
}

func (s *Service) FindSimilarTitles(ctx context.Context, appidOrTitle string, channels []string, includeValveGraph bool, limit int) (*models.SimilarResult, error) {
	clampedLimit := max(1, min(limit, MaxSearchLimit))
	if limit <= 0 {
		clampedLimit = 20
	}

	requested := make(map[string]bool, len(channels))
	for _, ch := range channels {
		c := strings.ToLower(strings.TrimSpace(ch))
		if c == "text" || c == "visual" || c == "audio" {
			requested[c] = true
		}
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer db.RollbackTx(ctx, tx)

	seed, err := s.resolveSeedTitle(ctx, tx, appidOrTitle)
	if err != nil || seed == nil {
		return nil, err
	}

	candLimit := max(DefaultCandidateLimit, min(ChannelCandidateLimit, clampedLimit*4))
	if len(requested) > 0 {
		s.configureHNSWSearch(ctx, tx, false, max(80, candLimit+8))
	}

	rankedLists := make(map[string][]int64, len(requested)+1)
	collectIDs := func(rows pgx.Rows, err error, capHint int) ([]int64, error) {
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		ids := make([]int64, 0, max(0, capHint))
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}

	if requested["text"] {
		var seedVec pgvector.HalfVector
		err := tx.QueryRow(ctx, `SELECT embedding FROM title_embeddings_text WHERE appid = $1`, seed.AppID).Scan(&seedVec)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && len(seedVec.Slice()) > 0 {
			rows, qerr := tx.Query(ctx,
				`SELECT other.appid
				 FROM title_embeddings_text other
				 WHERE other.appid <> $1
				 ORDER BY other.embedding <=> $2::halfvec ASC
				 LIMIT $3`,
				seed.AppID, seedVec, candLimit,
			)
			ids, err := collectIDs(rows, qerr, candLimit)
			if err != nil {
				return nil, err
			}
			if len(ids) > 0 {
				rankedLists["text"] = ids
			}
		}
	}

	if requested["visual"] {
		perFrameLimit := max(50, candLimit/2)
		seedRows, err := tx.Query(ctx,
			`SELECT embedding
			 FROM title_embeddings_visual
			 WHERE appid = $1
			 ORDER BY id ASC
			 LIMIT 4`,
			seed.AppID,
		)
		if err != nil {
			return nil, err
		}
		seedFrames := make([]pgvector.HalfVector, 0, 4)
		for seedRows.Next() {
			var fv pgvector.HalfVector
			if err := seedRows.Scan(&fv); err != nil {
				seedRows.Close()
				return nil, err
			}
			if len(fv.Slice()) > 0 {
				seedFrames = append(seedFrames, fv)
			}
		}
		seedRows.Close()
		if err := seedRows.Err(); err != nil {
			return nil, err
		}

		if len(seedFrames) > 0 {
			rows, qerr := tx.Query(ctx,
				`WITH seed_frames AS (
					SELECT unnest($2::halfvec[]) AS embedding
				),
				matches AS (
					SELECT m.appid, m.dist
					FROM seed_frames sf
					CROSS JOIN LATERAL (
						SELECT other.appid, (other.embedding <=> sf.embedding) AS dist
						FROM title_embeddings_visual other
						WHERE other.appid <> $1
						ORDER BY other.embedding <=> sf.embedding ASC
						LIMIT $3
					) m
				)
				SELECT appid
				FROM matches
				GROUP BY appid
				ORDER BY MIN(dist) ASC, appid ASC
				LIMIT $4`,
				seed.AppID, seedFrames, perFrameLimit, candLimit,
			)
			ids, err := collectIDs(rows, qerr, candLimit)
			if err != nil {
				return nil, err
			}
			if len(ids) > 0 {
				rankedLists["visual"] = ids
			}
		}
	}

	if requested["audio"] {
		var seedVec pgvector.HalfVector
		err := tx.QueryRow(ctx, `SELECT embedding FROM title_embeddings_audio WHERE appid = $1`, seed.AppID).Scan(&seedVec)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && len(seedVec.Slice()) > 0 {
			rows, qerr := tx.Query(ctx,
				`SELECT other.appid
				 FROM title_embeddings_audio other
				 WHERE other.appid <> $1
				 ORDER BY other.embedding <=> $2::halfvec ASC
				 LIMIT $3`,
				seed.AppID, seedVec, candLimit,
			)
			ids, err := collectIDs(rows, qerr, candLimit)
			if err != nil {
				return nil, err
			}
			if len(ids) > 0 {
				rankedLists["audio"] = ids
			}
		}
	}

	if includeValveGraph {
		rows, err := tx.Query(ctx,
			`SELECT st.similar_appid
			 FROM similar_titles st
			 JOIN titles t ON t.appid = st.similar_appid
			 WHERE st.appid = $1 AND st.similar_appid <> $1
			 ORDER BY st.rank ASC
			 LIMIT $2`,
			seed.AppID, ChannelCandidateLimit,
		)
		ids, err := collectIDs(rows, err, ChannelCandidateLimit)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			rankedLists["valve_graph"] = ids
		}
	}

	activeChannels := make([]string, 0, len(rankedLists))
	for ch := range rankedLists {
		activeChannels = append(activeChannels, ch)
	}
	sort.Strings(activeChannels)

	fused, err := ReciprocalRankFusion(rankedLists, s.rrfK, nil)
	if err != nil {
		return nil, err
	}
	if len(fused) > clampedLimit {
		fused = fused[:clampedLimit]
	}
	if len(fused) == 0 {
		return &models.SimilarResult{
			SeedTitle:      *seed,
			Hits:           []models.SearchHit{},
			ActiveChannels: activeChannels,
		}, nil
	}

	topIDs := make([]int64, len(fused))
	for i, item := range fused {
		topIDs[i] = item.AppID
	}

	rows, err := tx.Query(ctx,
		fmt.Sprintf("SELECT %s FROM titles t WHERE t.appid = ANY($1)", titleSummarySelectCols),
		topIDs,
	)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]models.TitleSummary, len(topIDs))
	for rows.Next() {
		summary, err := scanTitleSummary(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		byID[summary.AppID] = summary
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hits := make([]models.SearchHit, 0, len(fused))
	for _, item := range fused {
		if title, ok := byID[item.AppID]; ok {
			hits = append(hits, models.SearchHit{
				Title:        title,
				RRFScore:     item.RRFScore,
				ChannelRanks: item.ChannelRanks,
			})
		}
	}

	return &models.SimilarResult{
		SeedTitle:      *seed,
		Hits:           hits,
		ActiveChannels: activeChannels,
	}, nil
}

func (s *Service) GetTitleDetails(ctx context.Context, appid int64) (*models.TitleDetails, error) {
	var summary models.TitleSummary
	var relDate *time.Time
	var devsRaw, pubsRaw, genresRaw, catsRaw, deckRaw, ssRaw, gifsRaw []byte
	var tagNames []string
	var aboutTheGame, supportedLangs, microURL, hlsURL string
	var lastMod, updatedAt *time.Time

	err := s.db.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s,
			t.about_the_game, t.categories, t.supported_languages, t.deck_details_json,
			t.screenshots_json, t.inline_gifs_json, t.microtrailer_url, t.trailer_hls_url,
			t.last_modified_steam, t.updated_at
		FROM titles t
		WHERE t.appid = $1`, titleSummarySelectCols),
		appid,
	).Scan(
		&summary.AppID, &summary.Name, &summary.NameKO, &summary.ShortDescription, &summary.ShortDescriptionKO,
		&relDate, &summary.IsEarlyAccess, &summary.IsComingSoon, &summary.IsFree,
		&summary.PriceCents, &summary.Currency, &devsRaw, &pubsRaw, &genresRaw,
		&summary.HasKoreanUI, &summary.HasKoreanSubtitles, &summary.HasKoreanAudio,
		&summary.MetacriticScore, &summary.ReviewScoreDesc, &summary.ReviewsTotal, &summary.ReviewsPositive,
		&summary.ReviewPositivePct, &summary.MedianPlaytimeMinutes, &summary.DeckCategory, &summary.HeaderImageURL,
		&summary.HasDemo, &summary.HasOST, &tagNames,
		&aboutTheGame, &catsRaw, &supportedLangs, &deckRaw,
		&ssRaw, &gifsRaw, &microURL, &hlsURL,
		&lastMod, &updatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if relDate != nil {
		summary.ReleaseDate = &models.DateOnly{Time: relDate.UTC()}
	}
	summary.Developers = parseStringSliceJSON(devsRaw)
	summary.Publishers = parseStringSliceJSON(pubsRaw)
	summary.Genres = parseStringSliceJSON(genresRaw)
	summary.Tags = clampTags(tagNames)

	details := &models.TitleDetails{
		Title:              summary,
		AboutTheGame:       aboutTheGame,
		Categories:         parseStringSliceJSON(catsRaw),
		SupportedLanguages: supportedLangs,
		DeckDetails:        parseObjectJSON(deckRaw),
		Screenshots:        parseStringSliceJSON(ssRaw),
		InlineGIFs:         parseStringSliceJSON(gifsRaw),
		MicrotrailerURL:    microURL,
		TrailerHLSURL:      hlsURL,
		RelatedApps:        []models.RelatedApp{},
		Tags:               []models.TagInfo{},
		ReviewsEN:          []models.ReviewItem{},
		ReviewsKO:          []models.ReviewItem{},
		ReviewsNegative:    []models.ReviewItem{},
		Achievements:       models.AchievementSummary{Items: []models.AchievementItem{}},
		PatchNotes:         []models.PatchNoteItem{},
		SimilarAppIDs:      []int64{},
		LastModifiedSteam:  lastMod,
		UpdatedAt:          updatedAt,
	}

	// Related apps
	rows, err := s.db.Query(ctx, "SELECT appid, parent_appid, app_type, name FROM related_apps WHERE parent_appid = $1 ORDER BY app_type, appid", appid)
	if err != nil {
		return nil, fmt.Errorf("query related_apps for appid %d: %w", appid, err)
	}
	for rows.Next() {
		var r models.RelatedApp
		if err := rows.Scan(&r.AppID, &r.ParentAppID, &r.AppType, &r.Name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan related_apps for appid %d: %w", appid, err)
		}
		details.RelatedApps = append(details.RelatedApps, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate related_apps for appid %d: %w", appid, err)
	}

	// Tags
	rows, err = s.db.Query(ctx,
		`SELECT tg.tag_id, tg.name_en, tg.name_ko, tt.weight
		 FROM title_tags tt JOIN tags tg ON tg.tag_id = tt.tag_id
		 WHERE tt.appid = $1 ORDER BY tt.weight DESC, tg.tag_id ASC`, appid)
	if err != nil {
		return nil, fmt.Errorf("query title_tags for appid %d: %w", appid, err)
	}
	for rows.Next() {
		var ti models.TagInfo
		if err := rows.Scan(&ti.TagID, &ti.NameEN, &ti.NameKO, &ti.Weight); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan title_tags for appid %d: %w", appid, err)
		}
		details.Tags = append(details.Tags, ti)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate title_tags for appid %d: %w", appid, err)
	}

	// Reviews EN, KO, Negative
	scanReviews := func(section, query string) ([]models.ReviewItem, error) {
		out := []models.ReviewItem{}
		rRows, qerr := s.db.Query(ctx, query, appid)
		if qerr != nil {
			return nil, fmt.Errorf("query %s for appid %d: %w", section, appid, qerr)
		}
		defer rRows.Close()
		for rRows.Next() {
			var r models.ReviewItem
			if serr := rRows.Scan(&r.RecommendationID, &r.AppID, &r.Language, &r.VotedUp, &r.ReviewText,
				&r.VotesUp, &r.PlaytimeForeverMin, &r.PlaytimeAtReviewMin, &r.WrittenDuringEarlyAccess, &r.SteamDeck, &r.CreatedAt); serr != nil {
				return nil, fmt.Errorf("scan %s for appid %d: %w", section, appid, serr)
			}
			out = append(out, r)
		}
		if rerr := rRows.Err(); rerr != nil {
			return nil, fmt.Errorf("iterate %s for appid %d: %w", section, appid, rerr)
		}
		return out, nil
	}
	if details.ReviewsEN, err = scanReviews("reviews_en", `SELECT recommendation_id, appid, language, voted_up, review_text, votes_up, playtime_forever_min, playtime_at_review_min, written_during_early_access, steam_deck, created_at FROM reviews WHERE appid = $1 AND language = 'english' ORDER BY votes_up DESC, created_at DESC NULLS LAST LIMIT 10`); err != nil {
		return nil, err
	}
	if details.ReviewsKO, err = scanReviews("reviews_ko", `SELECT recommendation_id, appid, language, voted_up, review_text, votes_up, playtime_forever_min, playtime_at_review_min, written_during_early_access, steam_deck, created_at FROM reviews WHERE appid = $1 AND language = 'koreana' ORDER BY votes_up DESC, created_at DESC NULLS LAST LIMIT 10`); err != nil {
		return nil, err
	}
	if details.ReviewsNegative, err = scanReviews("reviews_negative", `SELECT recommendation_id, appid, language, voted_up, review_text, votes_up, playtime_forever_min, playtime_at_review_min, written_during_early_access, steam_deck, created_at FROM reviews WHERE appid = $1 AND voted_up = FALSE ORDER BY votes_up DESC, created_at DESC NULLS LAST LIMIT 10`); err != nil {
		return nil, err
	}

	// Achievements
	rows, err = s.db.Query(ctx, `SELECT api_name, display_name, description, global_percent FROM achievements WHERE appid = $1 ORDER BY global_percent DESC NULLS LAST, api_name ASC LIMIT 50`, appid)
	if err != nil {
		return nil, fmt.Errorf("query achievements for appid %d: %w", appid, err)
	}
	for rows.Next() {
		var a models.AchievementItem
		if err := rows.Scan(&a.APIName, &a.DisplayName, &a.Description, &a.GlobalPercent); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan achievements for appid %d: %w", appid, err)
		}
		details.Achievements.Items = append(details.Achievements.Items, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate achievements for appid %d: %w", appid, err)
	}

	var avgPct, minPct *float64
	if err := s.db.QueryRow(ctx, `SELECT COUNT(*), AVG(global_percent), MIN(global_percent) FROM achievements WHERE appid = $1`, appid).Scan(&details.Achievements.TotalCount, &avgPct, &minPct); err != nil {
		return nil, fmt.Errorf("query achievement summary for appid %d: %w", appid, err)
	}
	if avgPct != nil {
		v := math.Round(*avgPct*100) / 100
		details.Achievements.AvgGlobalPercent = &v
	}
	if minPct != nil {
		v := math.Round(*minPct*100) / 100
		details.Achievements.RarestGlobalPercent = &v
	}

	// Patch notes
	rows, err = s.db.Query(ctx, `SELECT gid, title, contents_snippet, published_at FROM patch_notes WHERE appid = $1 ORDER BY published_at DESC NULLS LAST LIMIT 10`, appid)
	if err != nil {
		return nil, fmt.Errorf("query patch_notes for appid %d: %w", appid, err)
	}
	for rows.Next() {
		var p models.PatchNoteItem
		if err := rows.Scan(&p.GID, &p.Title, &p.ContentsSnippet, &p.PublishedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan patch_notes for appid %d: %w", appid, err)
		}
		details.PatchNotes = append(details.PatchNotes, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate patch_notes for appid %d: %w", appid, err)
	}

	// Similar appids
	rows, err = s.db.Query(ctx, `SELECT similar_appid FROM similar_titles WHERE appid = $1 ORDER BY rank ASC LIMIT 20`, appid)
	if err != nil {
		return nil, fmt.Errorf("query similar_titles for appid %d: %w", appid, err)
	}
	for rows.Next() {
		var simID int64
		if err := rows.Scan(&simID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan similar_titles for appid %d: %w", appid, err)
		}
		details.SimilarAppIDs = append(details.SimilarAppIDs, simID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate similar_titles for appid %d: %w", appid, err)
	}

	return details, nil
}

// IsRenderableImageURL excludes video formats (.mp4, .webm) that cannot be decoded as static/GIF images.
func IsRenderableImageURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	ext := strings.ToLower(path.Ext(u.Path))
	return ext != ".mp4" && ext != ".webm"
}

func (s *Service) GetTitleVisualURLs(ctx context.Context, appid int64, maxImages int) ([]models.VisualAsset, error) {
	clamped := max(1, min(maxImages, 20))
	var headerURL string
	var ssRaw, gifRaw []byte
	err := s.db.QueryRow(ctx,
		`SELECT header_image_url, screenshots_json, inline_gifs_json FROM titles WHERE appid = $1`,
		appid,
	).Scan(&headerURL, &ssRaw, &gifRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	assets := make([]models.VisualAsset, 0, clamped)
	seen := make(map[string]struct{}, clamped)
	add := func(kind, raw string) {
		if len(assets) >= clamped || raw == "" {
			return
		}
		safe := media.NormalizeSteamMediaURL(raw)
		if safe == "" || !IsRenderableImageURL(safe) {
			return
		}
		if _, dup := seen[safe]; dup {
			return
		}
		seen[safe] = struct{}{}
		assets = append(assets, models.VisualAsset{Kind: kind, URL: safe})
	}

	for _, g := range parseStringSliceJSON(gifRaw) {
		add("gif", g)
	}
	for _, ss := range parseStringSliceJSON(ssRaw) {
		add("screenshot", ss)
	}
	add("header", headerURL)
	return assets, nil
}

const catalogStatsSQL = `
	SELECT
		(SELECT COUNT(*) FROM titles),
		cs.basic_synced,
		cs.details_synced,
		cs.reviews_synced,
		cs.extras_synced,
		cs.error_titles,
		(SELECT COUNT(*) FROM related_apps),
		(SELECT COUNT(*) FROM tags),
		(SELECT COUNT(*) FROM reviews),
		(SELECT COUNT(*) FROM achievements),
		(SELECT COUNT(*) FROM patch_notes),
		(SELECT COUNT(*) FROM similar_titles),
		(SELECT COUNT(*) FROM title_embeddings_text),
		vis.visual_titles,
		vis.visual_frames,
		(SELECT COUNT(*) FROM title_embeddings_audio)
	FROM (
		SELECT
			COUNT(*) FILTER (WHERE basic_synced_at IS NOT NULL) AS basic_synced,
			COUNT(*) FILTER (WHERE details_synced_at IS NOT NULL) AS details_synced,
			COUNT(*) FILTER (WHERE reviews_synced_at IS NOT NULL) AS reviews_synced,
			COUNT(*) FILTER (WHERE extras_synced_at IS NOT NULL) AS extras_synced,
			COUNT(*) FILTER (WHERE consecutive_errors > 0) AS error_titles
		FROM crawl_state
	) cs
	CROSS JOIN (
		SELECT
			COUNT(DISTINCT appid) AS visual_titles,
			COUNT(*) AS visual_frames
		FROM title_embeddings_visual
	) vis
`

func (s *Service) loadCatalogStatsSnapshot(ctx context.Context) (catalogStatsSnapshot, error) {
	rt, err := s.db.GetRuntimeSettings(ctx)
	if err != nil {
		return catalogStatsSnapshot{}, err
	}

	var st models.CatalogStats
	err = s.db.QueryRow(ctx, catalogStatsSQL).Scan(
		&st.TotalTitles, &st.BasicSynced, &st.DetailsSynced, &st.ReviewsSynced, &st.ExtrasSynced,
		&st.ErrorTitles, &st.RelatedAppsCount, &st.TagsCount, &st.ReviewsCount, &st.AchievementsCount,
		&st.PatchNotesCount, &st.SimilarTitlesCount, &st.TextEmbedded, &st.VisualEmbeddedTitles,
		&st.VisualEmbeddedFrames, &st.AudioEmbedded,
	)
	if err != nil {
		return catalogStatsSnapshot{}, err
	}

	var dbLast429 *time.Time
	if raw, ok, _ := s.db.GetMetadata(ctx, "last_429_at"); ok && raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			dbLast429 = &parsed
		}
	}
	dbTotal429 := 0
	if raw, ok, _ := s.db.GetMetadata(ctx, "total_429_count"); ok && raw != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && parsed > 0 {
			dbTotal429 = parsed
		}
	}

	st.RuntimeSettings = rt
	return catalogStatsSnapshot{
		stats:      st,
		dbLast429:  dbLast429,
		dbTotal429: dbTotal429,
	}, nil
}

func overlayLiveCatalogStatus(snap catalogStatsSnapshot, crawlerStatus models.CrawlerStatus, embedderStatus models.EmbedderStatus) models.CatalogStats {
	st := snap.stats
	if st.RuntimeSettings.UpdatedAt != nil {
		ts := *st.RuntimeSettings.UpdatedAt
		st.RuntimeSettings.UpdatedAt = &ts
	}
	st.Crawler = crawlerStatus
	st.Embedder = embedderStatus
	if crawlerStatus.Last429At != nil {
		ts := *crawlerStatus.Last429At
		st.Last429At = &ts
	} else if snap.dbLast429 != nil {
		ts := *snap.dbLast429
		st.Last429At = &ts
	} else {
		st.Last429At = nil
	}
	st.Total429Count = max(crawlerStatus.Total429Count, snap.dbTotal429)
	return st
}

func (s *Service) GetCatalogStats(ctx context.Context, crawlerStatus models.CrawlerStatus, embedderStatus models.EmbedderStatus) (models.CatalogStats, error) {
	now := s.now()
	s.statsMu.RLock()
	if !s.statsExpires.IsZero() && now.Before(s.statsExpires) {
		snap := s.statsSnap
		s.statsMu.RUnlock()
		return overlayLiveCatalogStatus(snap, crawlerStatus, embedderStatus), nil
	}
	s.statsMu.RUnlock()

	if err := ctx.Err(); err != nil {
		return models.CatalogStats{}, err
	}

	loader := s.statsLoader
	if loader == nil {
		loader = s.loadCatalogStatsSnapshot
	}

	resCh := s.statsGroup.DoChan("catalog_stats", func() (any, error) {
		// Re-check cache in case a previous flight just populated it.
		s.statsMu.RLock()
		if !s.statsExpires.IsZero() && s.now().Before(s.statsExpires) {
			snap := s.statsSnap
			s.statsMu.RUnlock()
			return snap, nil
		}
		s.statsMu.RUnlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCatalogStatsTimeout)
		defer cancel()
		snap, err := loader(loadCtx)
		if err != nil {
			return catalogStatsSnapshot{}, err
		}
		s.statsMu.Lock()
		s.statsSnap = snap
		s.statsExpires = s.now().Add(s.getStatsTTL())
		s.statsMu.Unlock()
		return snap, nil
	})

	select {
	case res := <-resCh:
		if res.Err != nil {
			return models.CatalogStats{}, res.Err
		}
		snap := res.Val.(catalogStatsSnapshot)
		return overlayLiveCatalogStatus(snap, crawlerStatus, embedderStatus), nil
	case <-ctx.Done():
		return models.CatalogStats{}, ctx.Err()
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTitleSummary(row rowScanner) (models.TitleSummary, error) {
	var t models.TitleSummary
	var relDate *time.Time
	var devsRaw, pubsRaw, genresRaw []byte
	var tagNames []string
	err := row.Scan(
		&t.AppID, &t.Name, &t.NameKO, &t.ShortDescription, &t.ShortDescriptionKO,
		&relDate, &t.IsEarlyAccess, &t.IsComingSoon, &t.IsFree,
		&t.PriceCents, &t.Currency, &devsRaw, &pubsRaw, &genresRaw,
		&t.HasKoreanUI, &t.HasKoreanSubtitles, &t.HasKoreanAudio,
		&t.MetacriticScore, &t.ReviewScoreDesc, &t.ReviewsTotal, &t.ReviewsPositive,
		&t.ReviewPositivePct, &t.MedianPlaytimeMinutes, &t.DeckCategory, &t.HeaderImageURL,
		&t.HasDemo, &t.HasOST, &tagNames,
	)
	if err != nil {
		return models.TitleSummary{}, err
	}
	if relDate != nil {
		t.ReleaseDate = &models.DateOnly{Time: relDate.UTC()}
	}
	t.Developers = parseStringSliceJSON(devsRaw)
	t.Publishers = parseStringSliceJSON(pubsRaw)
	t.Genres = parseStringSliceJSON(genresRaw)
	t.Tags = clampTags(tagNames)
	return t, nil
}

func scanSearchHitRow(row rowScanner) (models.SearchHit, int, error) {
	var t models.TitleSummary
	var relDate *time.Time
	var devsRaw, pubsRaw, genresRaw []byte
	var tagNames []string
	var rrfScore float64
	var ranksRaw []byte
	var totalMatches int

	err := row.Scan(
		&t.AppID, &t.Name, &t.NameKO, &t.ShortDescription, &t.ShortDescriptionKO,
		&relDate, &t.IsEarlyAccess, &t.IsComingSoon, &t.IsFree,
		&t.PriceCents, &t.Currency, &devsRaw, &pubsRaw, &genresRaw,
		&t.HasKoreanUI, &t.HasKoreanSubtitles, &t.HasKoreanAudio,
		&t.MetacriticScore, &t.ReviewScoreDesc, &t.ReviewsTotal, &t.ReviewsPositive,
		&t.ReviewPositivePct, &t.MedianPlaytimeMinutes, &t.DeckCategory, &t.HeaderImageURL,
		&t.HasDemo, &t.HasOST, &tagNames,
		&rrfScore, &ranksRaw, &totalMatches,
	)
	if err != nil {
		return models.SearchHit{}, 0, err
	}
	if relDate != nil {
		t.ReleaseDate = &models.DateOnly{Time: relDate.UTC()}
	}
	t.Developers = parseStringSliceJSON(devsRaw)
	t.Publishers = parseStringSliceJSON(pubsRaw)
	t.Genres = parseStringSliceJSON(genresRaw)
	t.Tags = clampTags(tagNames)

	ranks := map[string]int{}
	_ = json.Unmarshal(ranksRaw, &ranks)
	if ranks == nil {
		ranks = map[string]int{}
	}

	return models.SearchHit{
		Title:        t,
		RRFScore:     rrfScore,
		ChannelRanks: ranks,
	}, totalMatches, nil
}

func parseStringSliceJSON(raw []byte) []string {
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		return []string{}
	}
	return out
}

func parseObjectJSON(raw []byte) map[string]any {
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		return map[string]any{}
	}
	return out
}

func clampTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	if len(tags) > 15 {
		return tags[:15]
	}
	return tags
}
