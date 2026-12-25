package crawler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/models"
)

const (
	tagSyncInterval        = 7 * 24 * time.Hour
	appListUpsertChunkSize = 500
)

// AppListEntry represents one discovered standalone Steam game.
type AppListEntry struct {
	AppID        int64
	Name         string
	LastModified *time.Time
}

// TagUpsert represents a localized Steam tag entry.
type TagUpsert struct {
	TagID  int
	NameEN string
	NameKO string
}

// BasicBrowseUpdate represents a parsed item from IStoreBrowseService/GetItems.
type BasicBrowseUpdate struct {
	Title    ParsedTitle
	TagPairs []TagWeight
}

// EnrichPayload bundles all collected Signals for a single Title.
type EnrichPayload struct {
	AppID           int64
	HasENDetails    bool
	Title           ParsedTitle
	RelatedApps     []models.RelatedApp
	Reviews         []models.ReviewItem
	ReviewsTotal    int
	ReviewsPositive int
	ReviewPosPct    *int
	ReviewScoreDesc string
	MedianPlaytime  *int
	DeckCategory    string
	DeckDetails     map[string]any
	Achievements    []models.AchievementItem
	PatchNotes      []models.PatchNoteItem
	SimilarAppIDs   []int64
	NextRefreshAt   time.Time
}

// Store abstracts persistence operations required by CrawlerWorker.
type Store interface {
	GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error)
	GetMetadata(ctx context.Context, key string) (string, bool, error)
	SetMetadata(ctx context.Context, key, value string) error
	UpsertTags(ctx context.Context, tags []TagUpsert) error
	UpsertAppListPage(ctx context.Context, entries []AppListEntry) error
	ListPendingBasicAppIDs(ctx context.Context, limit int) ([]int64, error)
	SaveBasicBrowseBatch(ctx context.Context, requestedAppIDs []int64, updates []BasicBrowseUpdate) error
	NextTitleToEnrich(ctx context.Context, refreshMode bool) (int64, bool, error)
	SaveEnrichedTitle(ctx context.Context, payload EnrichPayload) error
	RecordTitleError(ctx context.Context, appid int64, errMsg string) error
}

// ComputeNextRefreshAt picks 14d refresh for active/recent/EA/upcoming Titles and 90d for older quiet Titles.
func ComputeNextRefreshAt(now time.Time, releaseDate *models.DateOnly, isEarlyAccess, isComingSoon bool, latestPatchAt *time.Time, activeDays, inactiveDays int) time.Time {
	isRecentRelease := releaseDate != nil && !releaseDate.Time.IsZero() && now.Sub(releaseDate.Time) <= 180*24*time.Hour
	isRecentPatch := latestPatchAt != nil && now.Sub(*latestPatchAt) <= 60*24*time.Hour
	if isEarlyAccess || isComingSoon || isRecentRelease || isRecentPatch {
		return now.Add(time.Duration(activeDays) * 24 * time.Hour)
	}
	return now.Add(time.Duration(inactiveDays) * 24 * time.Hour)
}

// Worker orchestrates continuous polite Steam Signal harvesting.
type Worker struct {
	store Store
	steam *SteamClient
	cfg   config.Config
	nowFn func() time.Time

	mu           sync.RWMutex
	running      bool
	phase        string
	currentAppID *int64
	lastError    string
	lastCycleAt  *time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func NewWorker(store Store, steam *SteamClient, cfg config.Config) *Worker {
	return &Worker{
		store: store,
		steam: steam,
		cfg:   cfg,
		nowFn: func() time.Time { return time.Now().UTC() },
		phase: "idle",
	}
}

func (w *Worker) Status() models.CrawlerStatus {
	w.mu.RLock()
	running := w.running
	phase := w.phase
	var curID *int64
	if w.currentAppID != nil {
		cp := *w.currentAppID
		curID = &cp
	}
	lastErr := w.lastError
	var lastCycle *time.Time
	if w.lastCycleAt != nil {
		cp := *w.lastCycleAt
		lastCycle = &cp
	}
	w.mu.RUnlock()

	last429, total429 := w.steam.Snapshot429()
	return models.CrawlerStatus{
		Running:       running,
		Phase:         phase,
		CurrentAppID:  curID,
		Last429At:     last429,
		Total429Count: total429,
		LastError:     lastErr,
		LastCycleAt:   lastCycle,
	}
}

func (w *Worker) setState(phase string, appid *int64) {
	w.mu.Lock()
	w.phase = phase
	w.currentAppID = appid
	w.mu.Unlock()
}

func (w *Worker) Start(parentCtx context.Context) {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	w.cancel = cancel
	w.done = make(chan struct{})
	w.running = true
	w.mu.Unlock()

	go w.runLoop(ctx)
}

func (w *Worker) Stop() {
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.cancel = nil
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	w.mu.Lock()
	w.running = false
	w.phase = "stopped"
	w.currentAppID = nil
	w.mu.Unlock()
}

func (w *Worker) runLoop(ctx context.Context) {
	defer func() {
		w.mu.Lock()
		w.running = false
		w.phase = "idle"
		w.currentAppID = nil
		done := w.done
		w.mu.Unlock()
		if done != nil {
			close(done)
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		var delay time.Duration
		didWork, err := w.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			safeErr := truncateRunes(w.steam.safeText(err.Error()), 300)
			w.mu.Lock()
			w.lastError = safeErr
			w.mu.Unlock()
			if errors.Is(err, ErrSteamRateLimit) {
				slog.Warn("crawler hit rate-limit ceiling; cooling down", "err", safeErr)
				delay = min(60*time.Second, w.cfg.SteamMaxBackoff)
			} else {
				slog.Warn("crawler cycle failed", "err", safeErr)
				delay = w.cfg.CrawlerPollInterval
			}
		} else {
			now := w.nowFn()
			w.mu.Lock()
			w.lastCycleAt = &now
			w.lastError = ""
			w.mu.Unlock()
			if didWork {
				delay = 250 * time.Millisecond
			} else {
				delay = w.cfg.CrawlerPollInterval
			}
		}

		if err := sleepContext(ctx, delay); err != nil {
			return
		}
	}
}

// RunOnce executes a single bounded crawler work unit. Returns true if work was performed.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	rt, err := w.store.GetRuntimeSettings(ctx)
	if err != nil {
		return false, err
	}
	w.steam.SetStorefrontDelayMS(rt.StorefrontDelayMS)
	if !rt.CrawlerEnabled {
		w.setState("paused", nil)
		return false, nil
	}

	if did, err := w.maybeSyncTags(ctx); err != nil || did {
		return did, err
	}
	if did, err := w.maybeSyncAppList(ctx); err != nil || did {
		return did, err
	}
	if n, err := w.syncBasicBatch(ctx); err != nil || n > 0 {
		return n > 0, err
	}
	if did, err := w.enrichNextTitle(ctx, false); err != nil || did {
		return did, err
	}
	if did, err := w.enrichNextTitle(ctx, true); err != nil || did {
		return did, err
	}

	w.setState("idle", nil)
	return false, nil
}

func (w *Worker) maybeSyncTags(ctx context.Context) (bool, error) {
	if !w.steam.HasAPIKey() {
		return false, nil
	}
	rawTS, ok, err := w.store.GetMetadata(ctx, "last_tag_sync_at")
	if err != nil {
		return false, err
	}
	if ok && rawTS != "" {
		if lastDT, err := time.Parse(time.RFC3339Nano, rawTS); err == nil {
			if w.nowFn().Sub(lastDT) < tagSyncInterval {
				return false, nil
			}
		}
	}

	w.setState("sync_tags", nil)
	enTags, err := w.steam.GetTagList(ctx, "english")
	if err != nil {
		return false, err
	}
	koTags, err := w.steam.GetTagList(ctx, "koreana")
	if err != nil {
		return false, err
	}

	koByID := make(map[int]string, len(koTags))
	for _, item := range koTags {
		if tid, ok := toInt(item["tagid"]); ok {
			koByID[tid] = strings.TrimSpace(toString(item["name"]))
		}
	}

	upserts := make([]TagUpsert, 0, len(enTags))
	for _, item := range enTags {
		tid, ok := toInt(item["tagid"])
		if !ok {
			continue
		}
		nameEN := strings.TrimSpace(toString(item["name"]))
		if nameEN == "" {
			continue
		}
		upserts = append(upserts, TagUpsert{
			TagID:  tid,
			NameEN: nameEN,
			NameKO: koByID[tid],
		})
	}
	if err := w.store.UpsertTags(ctx, upserts); err != nil {
		return false, err
	}
	if err := w.store.SetMetadata(ctx, "last_tag_sync_at", w.nowFn().Format(time.RFC3339Nano)); err != nil {
		return false, err
	}
	slog.Info("synced Steam tags (EN + KO)", "count", len(upserts))
	return true, nil
}

func (w *Worker) maybeSyncAppList(ctx context.Context) (bool, error) {
	if !w.steam.HasAPIKey() {
		return false, nil
	}
	now := w.nowFn()
	lastSyncISO, _, err := w.store.GetMetadata(ctx, "last_app_list_sync_at")
	if err != nil {
		return false, err
	}
	cursorRaw, _, err := w.store.GetMetadata(ctx, "app_list_last_appid")
	if err != nil {
		return false, err
	}
	cursor := strings.TrimSpace(cursorRaw)

	if cursor == "" && lastSyncISO != "" {
		if lastDT, err := time.Parse(time.RFC3339Nano, lastSyncISO); err == nil {
			if now.Sub(lastDT) < time.Duration(w.cfg.CrawlerIncrementalIntervalHours)*time.Hour {
				return false, nil
			}
		}
	}

	w.setState("sync_app_list", nil)
	var lastAppID int64
	if cursor != "" {
		if v, err := strconv.ParseInt(cursor, 10, 64); err == nil && v > 0 {
			lastAppID = v
		}
	}

	var ifModifiedSince *int64
	activeSinceRaw, _, err := w.store.GetMetadata(ctx, "app_list_active_since_epoch")
	if err != nil {
		return false, err
	}
	if lastAppID == 0 {
		prevEpochRaw, _, err := w.store.GetMetadata(ctx, "last_app_list_sync_epoch")
		if err != nil {
			return false, err
		}
		if prevEpoch, err := strconv.ParseInt(strings.TrimSpace(prevEpochRaw), 10, 64); err == nil && prevEpoch > 0 && lastSyncISO != "" {
			ifModifiedSince = &prevEpoch
			if err := w.store.SetMetadata(ctx, "app_list_active_since_epoch", strconv.FormatInt(prevEpoch, 10)); err != nil {
				return false, err
			}
		} else {
			if err := w.store.SetMetadata(ctx, "app_list_active_since_epoch", ""); err != nil {
				return false, err
			}
		}
	} else if activeEpoch, err := strconv.ParseInt(strings.TrimSpace(activeSinceRaw), 10, 64); err == nil && activeEpoch > 0 {
		ifModifiedSince = &activeEpoch
	}

	apps, haveMore, nextLast, err := w.steam.GetAppList(ctx, ifModifiedSince, lastAppID, 50_000)
	if err != nil {
		return false, err
	}

	entries := make([]AppListEntry, 0, len(apps))
	for _, entry := range apps {
		appid, ok := toInt64(entry["appid"])
		if !ok || appid <= 0 {
			continue
		}
		var lastMod *time.Time
		if ts, ok := toInt64(entry["last_modified"]); ok && ts > 0 {
			t := time.Unix(ts, 0).UTC()
			lastMod = &t
		}
		entries = append(entries, AppListEntry{
			AppID:        appid,
			Name:         strings.TrimSpace(toString(entry["name"])),
			LastModified: lastMod,
		})
	}

	if err := w.store.UpsertAppListPage(ctx, entries); err != nil {
		return false, err
	}

	if haveMore {
		if nextLast <= lastAppID {
			slog.Warn("GetAppList returned non-advancing cursor", "last_appid", lastAppID, "next_last_appid", nextLast)
			return false, fmt.Errorf("%w: GetAppList cursor did not advance (last=%d next=%d)", ErrSteamAPI, lastAppID, nextLast)
		}
		if err := w.store.SetMetadata(ctx, "app_list_last_appid", strconv.FormatInt(nextLast, 10)); err != nil {
			return false, err
		}
	} else {
		if err := w.store.SetMetadata(ctx, "app_list_last_appid", ""); err != nil {
			return false, err
		}
		if err := w.store.SetMetadata(ctx, "app_list_active_since_epoch", ""); err != nil {
			return false, err
		}
		if err := w.store.SetMetadata(ctx, "last_app_list_sync_at", now.Format(time.RFC3339Nano)); err != nil {
			return false, err
		}
		if err := w.store.SetMetadata(ctx, "last_app_list_sync_epoch", strconv.FormatInt(now.Unix(), 10)); err != nil {
			return false, err
		}
	}
	slog.Info("GetAppList discovered/updated titles", "count", len(entries), "have_more", haveMore)
	return true, nil
}

func (w *Worker) syncBasicBatch(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	appids, err := w.store.ListPendingBasicAppIDs(ctx, w.cfg.CrawlerBrowseBatchSize)
	if err != nil || len(appids) == 0 {
		return 0, err
	}
	first := appids[0]
	w.setState("basic_browse_batch", &first)

	items, err := w.steam.GetStoreBrowseItems(ctx, appids, "US", "english")
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// Never poison all 50 appids on transient 5xx, network, or rate-limit errors.
		if errors.Is(err, ErrSteamRateLimit) || errors.Is(err, ErrSteamTransient) {
			return 0, err
		}
		safeErr := truncateRunes(w.steam.safeText(err.Error()), 400)
		slog.Warn("basic browse batch failed", "count", len(appids), "first", appids[0], "err", safeErr)
		for _, id := range appids {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			_ = w.store.RecordTitleError(ctx, id, safeErr)
		}
		return len(appids), nil
	}

	updates := make([]BasicBrowseUpdate, 0, len(items))
	for _, item := range items {
		parsed, tagPairs := ParseStoreBrowseItem(item)
		if parsed.AppID <= 0 {
			continue
		}
		updates = append(updates, BasicBrowseUpdate{Title: parsed, TagPairs: tagPairs})
	}
	if err := w.store.SaveBasicBrowseBatch(ctx, appids, updates); err != nil {
		return 0, err
	}
	return len(appids), nil
}

func (w *Worker) enrichNextTitle(ctx context.Context, refreshMode bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	appid, ok, err := w.store.NextTitleToEnrich(ctx, refreshMode)
	if err != nil || !ok {
		return false, err
	}
	phase := "deep_enrichment"
	if refreshMode {
		phase = "periodic_refresh"
	}
	w.setState(phase, &appid)

	if err := w.EnrichTitle(ctx, appid); err != nil {
		if errors.Is(err, ErrSteamRateLimit) || ctx.Err() != nil {
			return false, err
		}
		safeErr := truncateRunes(w.steam.safeText(err.Error()), 400)
		slog.Warn("failed enriching title", "appid", appid, "err", safeErr)
		_ = w.store.RecordTitleError(ctx, appid, safeErr)
		return true, nil
	}
	return true, nil
}

// EnrichTitle collects all Signals for a single Steam Title and saves them atomically.
func (w *Worker) EnrichTitle(ctx context.Context, appid int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	enDetails, err := w.steam.GetAppDetails(ctx, appid, "english", "us")
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	koDetails, err := w.steam.GetAppDetails(ctx, appid, "koreana", "kr")
	if err != nil {
		return err
	}
	parsedTitle, relatedApps := ParseAppDetails(appid, enDetails, koDetails)

	if err := ctx.Err(); err != nil {
		return err
	}
	enSummary, enReviews, err := w.steam.GetAppReviews(ctx, appid, "english", "all", 30)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, koReviews, err := w.steam.GetAppReviews(ctx, appid, "koreana", "all", 20)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, negReviews, err := w.steam.GetAppReviews(ctx, appid, "all", "negative", 15)
	if err != nil {
		return err
	}

	rawByID := make(map[string]map[string]any)
	rawList := make([]map[string]any, 0, min(MaxReviews, len(enReviews)+len(koReviews)+len(negReviews)))
	for _, list := range [][]map[string]any{enReviews, koReviews, negReviews} {
		for _, rev := range list {
			if len(rawList) >= MaxReviews {
				break
			}
			recID := strings.TrimSpace(toString(rev["recommendationid"]))
			if recID == "" {
				continue
			}
			if _, exists := rawByID[recID]; !exists {
				rawByID[recID] = rev
				rawList = append(rawList, rev)
			}
		}
		if len(rawList) >= MaxReviews {
			break
		}
	}
	medianPlaytime := ComputeMedianPlaytime(rawList)

	reviews := make([]models.ReviewItem, 0, len(rawList))
	for _, rev := range rawList {
		if len(reviews) >= MaxReviews {
			break
		}
		recID := strings.TrimSpace(toString(rev["recommendationid"]))
		author := asMap(rev["author"])
		lang := strings.TrimSpace(toString(rev["language"]))
		if lang == "" {
			lang = "english"
		}
		text := truncateRunes(toString(rev["review"]), 4000)
		votesUp, _ := toInt(rev["votes_up"])
		ptForever, _ := toInt(author["playtime_forever"])
		ptAtRev, _ := toInt(author["playtime_at_review"])
		var createdAt *time.Time
		if ts, ok := toInt64(rev["timestamp_created"]); ok && ts > 0 {
			t := time.Unix(ts, 0).UTC()
			createdAt = &t
		}
		votedUp := true
		if v, exists := rev["voted_up"]; exists {
			votedUp = toBool(v)
		}
		reviews = append(reviews, models.ReviewItem{
			RecommendationID:         recID,
			AppID:                    appid,
			Language:                 lang,
			VotedUp:                  votedUp,
			ReviewText:               text,
			VotesUp:                  votesUp,
			PlaytimeForeverMin:       ptForever,
			PlaytimeAtReviewMin:      ptAtRev,
			WrittenDuringEarlyAccess: toBool(rev["written_during_early_access"]),
			SteamDeck:                toBool(rev["primarily_steam_deck"]),
			CreatedAt:                createdAt,
		})
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	deckCategory, deckDetails := "unknown", map[string]any{}
	if deckPayload, err := w.steam.GetDeckCompatibility(ctx, appid); err == nil {
		deckCategory, deckDetails = ParseDeckCompatibility(deckPayload)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else if errors.Is(err, ErrSteamRateLimit) {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var similarIDs []int64
	if ids, err := w.steam.GetMoreLikeThis(ctx, appid, 20); err == nil {
		similarIDs = ids
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else if errors.Is(err, ErrSteamRateLimit) {
		return err
	}

	var achievements []models.AchievementItem
	if w.steam.HasAPIKey() {
		if err := ctx.Err(); err != nil {
			return err
		}
		schemaAch, err := w.steam.GetAchievementsSchema(ctx, appid)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrSteamRateLimit) {
			return err
		}
		if err == nil && len(schemaAch) > 0 {
			pctMap, pctErr := w.steam.GetGlobalAchievementPercentages(ctx, appid)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(pctErr, ErrSteamRateLimit) {
				return pctErr
			}
			for _, ach := range schemaAch {
				if len(achievements) >= MaxAchievements {
					break
				}
				apiName := strings.TrimSpace(toString(ach["name"]))
				if apiName == "" {
					continue
				}
				var pct *float64
				if pctMap != nil {
					if v, ok := pctMap[apiName]; ok {
						cp := v
						pct = &cp
					}
				}
				achievements = append(achievements, models.AchievementItem{
					APIName:       apiName,
					DisplayName:   strings.TrimSpace(toString(ach["displayName"])),
					Description:   strings.TrimSpace(toString(ach["description"])),
					GlobalPercent: pct,
				})
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var patchNotes []models.PatchNoteItem
	var latestPatchAt *time.Time
	rawNews, err := w.steam.GetPatchNotes(ctx, appid, 10)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrSteamRateLimit) {
		return err
	}
	if err == nil {
		for _, item := range rawNews {
			gid := strings.TrimSpace(toString(item["gid"]))
			if gid == "" {
				continue
			}
			var pubDT *time.Time
			if ts, ok := toInt64(item["date"]); ok && ts > 0 {
				t := time.Unix(ts, 0).UTC()
				pubDT = &t
				if latestPatchAt == nil || t.After(*latestPatchAt) {
					cp := t
					latestPatchAt = &cp
				}
			}
			title := truncateRunes(strings.TrimSpace(toString(item["title"])), 300)
			snippet := truncateRunes(StripHTML(toString(item["contents"])), 1000)
			patchNotes = append(patchNotes, models.PatchNoteItem{
				GID:             gid,
				Title:           title,
				ContentsSnippet: snippet,
				PublishedAt:     pubDT,
			})
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	reviewsTotal, _ := toInt(enSummary["total_reviews"])
	reviewsPositive, _ := toInt(enSummary["total_positive"])
	var reviewPosPct *int
	if reviewsTotal > 0 {
		pct := int(math.Round((float64(reviewsPositive) / float64(reviewsTotal)) * 100.0))
		reviewPosPct = &pct
	}
	reviewScoreDesc := strings.TrimSpace(toString(enSummary["review_score_desc"]))

	nextRefresh := ComputeNextRefreshAt(
		w.nowFn(),
		parsedTitle.ReleaseDate,
		parsedTitle.IsEarlyAccess,
		parsedTitle.IsComingSoon,
		latestPatchAt,
		w.cfg.CrawlerActiveRefreshDays,
		w.cfg.CrawlerInactiveRefreshDays,
	)

	return w.store.SaveEnrichedTitle(ctx, EnrichPayload{
		AppID:           appid,
		HasENDetails:    enDetails != nil,
		Title:           parsedTitle,
		RelatedApps:     relatedApps,
		Reviews:         reviews,
		ReviewsTotal:    reviewsTotal,
		ReviewsPositive: reviewsPositive,
		ReviewPosPct:    reviewPosPct,
		ReviewScoreDesc: reviewScoreDesc,
		MedianPlaytime:  medianPlaytime,
		DeckCategory:    deckCategory,
		DeckDetails:     deckDetails,
		Achievements:    achievements,
		PatchNotes:      patchNotes,
		SimilarAppIDs:   similarIDs,
		NextRefreshAt:   nextRefresh,
	})
}

// PGStore implements crawler.Store against *db.Database.
type PGStore struct {
	db *db.Database
}

func NewPGStore(database *db.Database) *PGStore {
	return &PGStore{db: database}
}

func (s *PGStore) GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error) {
	return s.db.GetRuntimeSettings(ctx)
}

func (s *PGStore) GetMetadata(ctx context.Context, key string) (string, bool, error) {
	return s.db.GetMetadata(ctx, key)
}

func (s *PGStore) SetMetadata(ctx context.Context, key, value string) error {
	return s.db.SetMetadata(ctx, key, value)
}

func rollbackWithTimeout(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}

func (s *PGStore) UpsertTags(ctx context.Context, tags []TagUpsert) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, t := range tags {
		if _, err := tx.Exec(ctx,
			`INSERT INTO tags (tag_id, name_en, name_ko)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (tag_id) DO UPDATE
			   SET name_en = EXCLUDED.name_en,
			       name_ko = COALESCE(NULLIF(EXCLUDED.name_ko, ''), tags.name_ko)`,
			t.TagID, t.NameEN, t.NameKO,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PGStore) UpsertAppListPage(ctx context.Context, entries []AppListEntry) error {
	if len(entries) == 0 {
		return nil
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b AppListEntry) int {
		return cmp.Compare(a.AppID, b.AppID)
	})
	for start := 0; start < len(sorted); start += appListUpsertChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+appListUpsertChunkSize, len(sorted))
		if err := s.upsertAppListChunk(ctx, sorted[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (s *PGStore) upsertAppListChunk(ctx context.Context, chunk []AppListEntry) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, e := range chunk {
		var existingMod *time.Time
		err := tx.QueryRow(ctx, "SELECT last_modified_steam FROM titles WHERE appid = $1", e.AppID).Scan(&existingMod)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		isNewer := e.LastModified != nil && existingMod != nil && e.LastModified.After(*existingMod)

		if _, err := tx.Exec(ctx,
			`INSERT INTO titles (appid, name, last_modified_steam, fts)
			 VALUES ($1, $2, $3, to_tsvector('simple', $4))
			 ON CONFLICT (appid) DO UPDATE
			   SET name = COALESCE(NULLIF(EXCLUDED.name, ''), titles.name),
			       last_modified_steam = COALESCE(EXCLUDED.last_modified_steam, titles.last_modified_steam),
			       updated_at = NOW()
			 WHERE titles.name IS DISTINCT FROM COALESCE(NULLIF(EXCLUDED.name, ''), titles.name)
			    OR titles.last_modified_steam IS DISTINCT FROM COALESCE(EXCLUDED.last_modified_steam, titles.last_modified_steam)`,
			e.AppID, e.Name, e.LastModified, e.Name,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO crawl_state (appid)
			 VALUES ($1)
			 ON CONFLICT (appid) DO UPDATE
			   SET next_refresh_at = LEAST(COALESCE(crawl_state.next_refresh_at, NOW()), NOW())
			 WHERE $2 AND crawl_state.details_synced_at IS NOT NULL`,
			e.AppID, isNewer,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PGStore) ListPendingBasicAppIDs(ctx context.Context, limit int) ([]int64, error) {
	rows, err := s.db.Pool().Query(ctx,
		`SELECT appid
		 FROM crawl_state
		 WHERE basic_synced_at IS NULL
		   AND (next_refresh_at IS NULL OR next_refresh_at <= NOW())
		 ORDER BY appid ASC
		 LIMIT $1`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PGStore) SaveBasicBrowseBatch(ctx context.Context, requestedAppIDs []int64, updates []BasicBrowseUpdate) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, upd := range updates {
		p := upd.Title
		ftsText := BuildFTSText(p, nil)
		devsJSON := mustJSONArray(p.Developers)
		pubsJSON := mustJSONArray(p.Publishers)
		ssJSON := mustJSONArray(p.Screenshots)
		var relDate *time.Time
		if p.ReleaseDate != nil && !p.ReleaseDate.Time.IsZero() {
			t := p.ReleaseDate.Time
			relDate = &t
		}

		cmdTag, err := tx.Exec(ctx,
			`UPDATE titles
			 SET name = COALESCE(NULLIF($1, ''), name),
			     short_description = COALESCE(NULLIF($2, ''), short_description),
			     release_date = COALESCE($3, release_date),
			     is_early_access = $4,
			     is_coming_soon = $5,
			     is_free = $6,
			     price_cents = COALESCE($7, price_cents),
			     currency = COALESCE(NULLIF($8, ''), currency),
			     developers = CASE WHEN $9::jsonb <> '[]'::jsonb THEN $9::jsonb ELSE developers END,
			     publishers = CASE WHEN $10::jsonb <> '[]'::jsonb THEN $10::jsonb ELSE publishers END,
			     review_score_desc = COALESCE(NULLIF($11, ''), review_score_desc),
			     reviews_total = GREATEST(reviews_total, $12),
			     reviews_positive = GREATEST(reviews_positive, $13),
			     review_positive_pct = COALESCE($14, review_positive_pct),
			     header_image_url = COALESCE(NULLIF($15, ''), header_image_url),
			     screenshots_json = CASE WHEN $16::jsonb <> '[]'::jsonb THEN $16::jsonb ELSE screenshots_json END,
			     microtrailer_url = COALESCE(NULLIF($17, ''), microtrailer_url),
			     trailer_hls_url = COALESCE(NULLIF($18, ''), trailer_hls_url),
			     fts = to_tsvector('simple', $19),
			     updated_at = NOW()
			 WHERE appid = $20`,
			p.Name, p.ShortDescription, relDate, p.IsEarlyAccess, p.IsComingSoon, p.IsFree,
			p.PriceCents, p.Currency, devsJSON, pubsJSON, p.ReviewScoreDesc,
			p.ReviewsTotal, p.ReviewsPositive, p.ReviewPositivePct, p.HeaderImageURL,
			ssJSON, p.MicrotrailerURL, p.TrailerHLSURL, ftsText, p.AppID,
		)
		if err != nil {
			return err
		}
		if cmdTag.RowsAffected() == 0 {
			continue
		}

		for _, tp := range upd.TagPairs {
			if _, err := tx.Exec(ctx,
				`INSERT INTO tags (tag_id, name_en) VALUES ($1, $2) ON CONFLICT (tag_id) DO NOTHING`,
				tp.TagID, fmt.Sprintf("tag:%d", tp.TagID),
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO title_tags (appid, tag_id, weight)
				 VALUES ($1, $2, $3)
				 ON CONFLICT (appid, tag_id) DO UPDATE SET weight = EXCLUDED.weight`,
				p.AppID, tp.TagID, tp.Weight,
			); err != nil {
				return err
			}
		}
	}

	for _, id := range requestedAppIDs {
		if _, err := tx.Exec(ctx,
			"UPDATE crawl_state SET basic_synced_at = NOW(), consecutive_errors = 0, last_error = '' WHERE appid = $1",
			id,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PGStore) NextTitleToEnrich(ctx context.Context, refreshMode bool) (int64, bool, error) {
	query := `SELECT appid FROM crawl_state
	          WHERE basic_synced_at IS NOT NULL
	            AND details_synced_at IS NULL
	            AND (next_refresh_at IS NULL OR next_refresh_at <= NOW())
	          ORDER BY appid ASC LIMIT 1`
	if refreshMode {
		query = `SELECT appid FROM crawl_state
		         WHERE details_synced_at IS NOT NULL
		           AND next_refresh_at IS NOT NULL
		           AND next_refresh_at <= NOW()
		         ORDER BY next_refresh_at ASC, appid ASC LIMIT 1`
	}
	var appid int64
	err := s.db.Pool().QueryRow(ctx, query).Scan(&appid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return appid, true, nil
}

func (s *PGStore) SaveEnrichedTitle(ctx context.Context, p EnrichPayload) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	tagRows, err := tx.Query(ctx,
		`SELECT tg.name_en, tg.name_ko
		 FROM title_tags tt
		 JOIN tags tg ON tg.tag_id = tt.tag_id
		 WHERE tt.appid = $1`,
		p.AppID,
	)
	if err != nil {
		return err
	}
	var tagNames []string
	for tagRows.Next() {
		var en, ko string
		if err := tagRows.Scan(&en, &ko); err != nil {
			tagRows.Close()
			return err
		}
		if en != "" {
			tagNames = append(tagNames, en)
		}
		if ko != "" {
			tagNames = append(tagNames, ko)
		}
	}
	tagRows.Close()
	if err := tagRows.Err(); err != nil {
		return err
	}

	deckJSON := mustJSONObject(p.DeckDetails)

	if p.HasENDetails {
		t := p.Title
		ftsText := BuildFTSText(t, tagNames)
		var relDate *time.Time
		if t.ReleaseDate != nil && !t.ReleaseDate.Time.IsZero() {
			cp := t.ReleaseDate.Time
			relDate = &cp
		}
		if _, err := tx.Exec(ctx,
			`UPDATE titles
			 SET name = COALESCE(NULLIF($1, ''), name),
			     name_ko = COALESCE(NULLIF($2, ''), name_ko),
			     short_description = COALESCE(NULLIF($3, ''), short_description),
			     short_description_ko = COALESCE(NULLIF($4, ''), short_description_ko),
			     about_the_game = COALESCE(NULLIF($5, ''), about_the_game),
			     release_date = COALESCE($6, release_date),
			     is_early_access = $7,
			     is_coming_soon = $8,
			     is_free = $9,
			     price_cents = COALESCE($10, price_cents),
			     currency = COALESCE(NULLIF($11, ''), currency),
			     developers = CASE WHEN $12::jsonb <> '[]'::jsonb THEN $12::jsonb ELSE developers END,
			     publishers = CASE WHEN $13::jsonb <> '[]'::jsonb THEN $13::jsonb ELSE publishers END,
			     genres = CASE WHEN $14::jsonb <> '[]'::jsonb THEN $14::jsonb ELSE genres END,
			     categories = CASE WHEN $15::jsonb <> '[]'::jsonb THEN $15::jsonb ELSE categories END,
			     supported_languages = COALESCE(NULLIF($16, ''), supported_languages),
			     has_korean_ui = $17,
			     has_korean_subtitles = $18,
			     has_korean_audio = $19,
			     metacritic_score = COALESCE($20, metacritic_score),
			     review_score_desc = CASE
			         WHEN review_score_desc = '' OR $21 >= reviews_total
			           THEN COALESCE(NULLIF($22, ''), review_score_desc)
			         ELSE review_score_desc
			       END,
			     reviews_total = GREATEST(reviews_total, $21),
			     reviews_positive = GREATEST(reviews_positive, $23),
			     review_positive_pct = CASE
			         WHEN review_positive_pct IS NULL OR $21 >= reviews_total
			           THEN COALESCE($24, review_positive_pct)
			         ELSE review_positive_pct
			       END,
			     median_playtime_minutes = COALESCE($25, median_playtime_minutes),
			     deck_category = CASE WHEN $26 <> 'unknown' THEN $26 ELSE deck_category END,
			     deck_details_json = CASE WHEN $27::jsonb <> '{}'::jsonb THEN $27::jsonb ELSE deck_details_json END,
			     header_image_url = COALESCE(NULLIF($28, ''), header_image_url),
			     screenshots_json = CASE WHEN $29::jsonb <> '[]'::jsonb THEN $29::jsonb ELSE screenshots_json END,
			     inline_gifs_json = CASE WHEN $30::jsonb <> '[]'::jsonb THEN $30::jsonb ELSE inline_gifs_json END,
			     microtrailer_url = COALESCE(NULLIF($31, ''), microtrailer_url),
			     trailer_hls_url = COALESCE(NULLIF($32, ''), trailer_hls_url),
			     fts = CASE WHEN $33 <> '' THEN to_tsvector('simple', $33) ELSE fts END,
			     updated_at = NOW()
			 WHERE appid = $34`,
			t.Name, t.NameKO, t.ShortDescription, t.ShortDescriptionKO, t.AboutTheGame,
			relDate, t.IsEarlyAccess, t.IsComingSoon, t.IsFree, t.PriceCents, t.Currency,
			mustJSONArray(t.Developers), mustJSONArray(t.Publishers), mustJSONArray(t.Genres), mustJSONArray(t.Categories),
			t.SupportedLanguages, t.HasKoreanUI, t.HasKoreanSubtitles, t.HasKoreanAudio, t.MetacriticScore,
			p.ReviewsTotal, p.ReviewScoreDesc, p.ReviewsPositive, p.ReviewPosPct, p.MedianPlaytime,
			p.DeckCategory, deckJSON, t.HeaderImageURL, mustJSONArray(t.Screenshots), mustJSONArray(t.InlineGIFs),
			t.MicrotrailerURL, t.TrailerHLSURL, ftsText, p.AppID,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE titles
			 SET name_ko = COALESCE(NULLIF($1, ''), name_ko),
			     short_description_ko = COALESCE(NULLIF($2, ''), short_description_ko),
			     median_playtime_minutes = COALESCE($3, median_playtime_minutes),
			     deck_category = CASE WHEN $4 <> 'unknown' THEN $4 ELSE deck_category END,
			     deck_details_json = CASE WHEN $5::jsonb <> '{}'::jsonb THEN $5::jsonb ELSE deck_details_json END,
			     updated_at = NOW()
			 WHERE appid = $6`,
			p.Title.NameKO, p.Title.ShortDescriptionKO, p.MedianPlaytime, p.DeckCategory, deckJSON, p.AppID,
		); err != nil {
			return err
		}
	}

	for _, rel := range p.RelatedApps {
		if _, err := tx.Exec(ctx,
			`INSERT INTO related_apps (appid, parent_appid, app_type, name)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (appid) DO UPDATE
			   SET parent_appid = EXCLUDED.parent_appid,
			       app_type = EXCLUDED.app_type,
			       name = COALESCE(NULLIF(EXCLUDED.name, ''), related_apps.name)`,
			rel.AppID, rel.ParentAppID, rel.AppType, rel.Name,
		); err != nil {
			return err
		}
	}

	for _, rev := range p.Reviews {
		if _, err := tx.Exec(ctx,
			`INSERT INTO reviews (
				recommendation_id, appid, language, voted_up, review_text,
				votes_up, playtime_forever_min, playtime_at_review_min,
				written_during_early_access, steam_deck, created_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (recommendation_id) DO UPDATE
			  SET votes_up = EXCLUDED.votes_up,
			      review_text = EXCLUDED.review_text,
			      playtime_forever_min = EXCLUDED.playtime_forever_min`,
			rev.RecommendationID, rev.AppID, rev.Language, rev.VotedUp, rev.ReviewText,
			rev.VotesUp, rev.PlaytimeForeverMin, rev.PlaytimeAtReviewMin,
			rev.WrittenDuringEarlyAccess, rev.SteamDeck, rev.CreatedAt,
		); err != nil {
			return err
		}
	}

	for _, ach := range p.Achievements {
		if _, err := tx.Exec(ctx,
			`INSERT INTO achievements (appid, api_name, display_name, description, global_percent)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (appid, api_name) DO UPDATE
			   SET display_name = EXCLUDED.display_name,
			       description = EXCLUDED.description,
			       global_percent = COALESCE(EXCLUDED.global_percent, achievements.global_percent)`,
			p.AppID, ach.APIName, ach.DisplayName, ach.Description, ach.GlobalPercent,
		); err != nil {
			return err
		}
	}

	for _, note := range p.PatchNotes {
		if _, err := tx.Exec(ctx,
			`INSERT INTO patch_notes (gid, appid, title, contents_snippet, published_at)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (gid) DO UPDATE
			   SET title = EXCLUDED.title,
			       contents_snippet = EXCLUDED.contents_snippet,
			       published_at = COALESCE(EXCLUDED.published_at, patch_notes.published_at)`,
			note.GID, p.AppID, note.Title, note.ContentsSnippet, note.PublishedAt,
		); err != nil {
			return err
		}
	}

	if len(p.SimilarAppIDs) > 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM similar_titles WHERE appid = $1", p.AppID); err != nil {
			return err
		}
		for idx, simID := range p.SimilarAppIDs {
			if _, err := tx.Exec(ctx,
				`INSERT INTO similar_titles (appid, similar_appid, rank)
				 VALUES ($1, $2, $3)
				 ON CONFLICT (appid, similar_appid) DO UPDATE SET rank = EXCLUDED.rank`,
				p.AppID, simID, idx+1,
			); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE crawl_state
		 SET details_synced_at = NOW(),
		     reviews_synced_at = NOW(),
		     extras_synced_at = NOW(),
		     text_embedded_at = NULL,
		     next_refresh_at = $1,
		     consecutive_errors = 0,
		     last_error = ''
		 WHERE appid = $2`,
		p.NextRefreshAt, p.AppID,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PGStore) RecordTitleError(ctx context.Context, appid int64, errMsg string) error {
	_, err := s.db.Pool().Exec(ctx,
		`UPDATE crawl_state
		 SET consecutive_errors = consecutive_errors + 1,
		     last_error = $1,
		     next_refresh_at = NOW() + make_interval(hours => LEAST(168, POWER(2, LEAST(consecutive_errors, 7))::int))
		 WHERE appid = $2`,
		errMsg, appid,
	)
	return err
}

func mustJSONArray(items []string) string {
	if items == nil {
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func mustJSONObject(m map[string]any) string {
	if m == nil {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}
