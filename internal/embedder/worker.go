package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
)

// TextTitleRow holds fields needed to build a Title's multilingual text document.
type TextTitleRow struct {
	AppID              int64
	Name               string
	NameKO             string
	ShortDescription   string
	ShortDescriptionKO string
	AboutTheGame       string
	Genres             []string
	Developers         []string
	TagNames           []string
	ReviewSnippets     []string
	AchievementNames   []string
}

// VisualTitleRow holds media URLs for visual channel embedding.
type VisualTitleRow struct {
	AppID           int64
	HeaderImageURL  string
	Screenshots     []string
	InlineGIFs      []string
	MicrotrailerURL string
}

// AudioTitleRow holds trailer URLs for audio channel embedding.
type AudioTitleRow struct {
	AppID           int64
	MicrotrailerURL string
	TrailerHLSURL   string
}

// VisualVectorRecord holds a single frame embedding to store in title_embeddings_visual.
type VisualVectorRecord struct {
	AppID      int64
	FrameKind  string
	FrameURL   string
	FrameIndex int
	ModelID    string
	VectorLit  string
}

// TextVectorRecord holds a text embedding to store in title_embeddings_text.
type TextVectorRecord struct {
	AppID     int64
	ModelID   string
	VectorLit string
}

// AudioVectorRecord holds an audio embedding to store in title_embeddings_audio.
type AudioVectorRecord struct {
	AppID     int64
	SourceURL string
	ModelID   string
	VectorLit string
}

// MediaClient abstracts Steam CDN fetching & ffmpeg extraction for testability.
type MediaClient interface {
	FetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error)
	FetchHLSSampleBytes(ctx context.Context, m3u8URL string, maxSegments int, maxBytes int64) ([]byte, error)
}

// Store abstracts DB queries and writes for EmbedderWorker.
type Store interface {
	GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error)
	ListPendingTextTitles(ctx context.Context, limit int) ([]TextTitleRow, error)
	SaveTextEmbeddings(ctx context.Context, records []TextVectorRecord) error
	ListPendingVisualTitles(ctx context.Context, limit int) ([]VisualTitleRow, error)
	SaveVisualEmbeddings(ctx context.Context, appIDsWithFrames []int64, completedAppIDs []int64, records []VisualVectorRecord) error
	ListPendingAudioTitles(ctx context.Context, limit int) ([]AudioTitleRow, error)
	SaveAudioEmbeddings(ctx context.Context, completedAppIDs []int64, records []AudioVectorRecord) error
}

// BuildTitleTextDocument builds a compact multilingual text representation of a Title for dense text embedding.
func BuildTitleTextDocument(row TextTitleRow, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4000
	}
	parts := make([]string, 0, 10)
	name := strings.TrimSpace(row.Name)
	nameKO := strings.TrimSpace(row.NameKO)
	if name != "" {
		parts = append(parts, "Title: "+name)
	}
	if nameKO != "" && nameKO != name {
		parts = append(parts, "제목: "+nameKO)
	}
	shortEN := strings.TrimSpace(row.ShortDescription)
	shortKO := strings.TrimSpace(row.ShortDescriptionKO)
	if shortEN != "" {
		parts = append(parts, shortEN)
	}
	if shortKO != "" && shortKO != shortEN {
		parts = append(parts, shortKO)
	}
	if genres := nonEmptyTrimmed(row.Genres); len(genres) > 0 {
		parts = append(parts, "Genres: "+strings.Join(genres, ", "))
	}
	if tags := nonEmptyTrimmed(row.TagNames); len(tags) > 0 {
		parts = append(parts, "Tags: "+strings.Join(tags, ", "))
	}
	if devs := nonEmptyTrimmed(row.Developers); len(devs) > 0 {
		parts = append(parts, "Developers: "+strings.Join(devs, ", "))
	}
	if about := strings.TrimSpace(row.AboutTheGame); about != "" {
		parts = append(parts, trimRunes(about, 1200))
	}
	if len(row.ReviewSnippets) > 0 {
		cleaned := make([]string, 0, min(8, len(row.ReviewSnippets)))
		for _, r := range row.ReviewSnippets {
			if s := strings.TrimSpace(r); s != "" {
				cleaned = append(cleaned, trimRunes(s, 250))
				if len(cleaned) >= 8 {
					break
				}
			}
		}
		if len(cleaned) > 0 {
			parts = append(parts, "Player Reviews:\n"+strings.Join(cleaned, "\n"))
		}
	}
	if len(row.AchievementNames) > 0 {
		cleaned := make([]string, 0, min(12, len(row.AchievementNames)))
		for _, a := range row.AchievementNames {
			if s := strings.TrimSpace(a); s != "" {
				cleaned = append(cleaned, s)
				if len(cleaned) >= 12 {
					break
				}
			}
		}
		if len(cleaned) > 0 {
			parts = append(parts, "Achievements: "+strings.Join(cleaned, ", "))
		}
	}

	doc := strings.TrimSpace(strings.Join(parts, "\n\n"))
	if doc == "" {
		return fmt.Sprintf("Steam Title %d", row.AppID)
	}
	return trimRunes(doc, maxChars)
}

func nonEmptyTrimmed(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func trimRunes(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

var (
	sensitiveParamRe = regexp.MustCompile(`(?i)([?&](?:key|token|password|secret)=)[^&\s"']+`)
	urlUserinfoRe    = regexp.MustCompile(`(://)[^/\s@]+@`)
)

// safeText redacts URL credentials/tokens, strips control characters, and truncates safely by runes.
func safeText(s string, maxRunes int) string {
	cleaned := sensitiveParamRe.ReplaceAllString(s, "${1}<redacted>")
	cleaned = urlUserinfoRe.ReplaceAllString(cleaned, "${1}<redacted>@")
	cleaned = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, cleaned)
	cleaned = strings.TrimSpace(cleaned)
	if maxRunes > 0 {
		return trimRunes(cleaned, maxRunes)
	}
	return cleaned
}

func suffixFromURL(rawURL, def string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return def
	}
	ext := strings.ToLower(path.Ext(u.Path))
	switch ext {
	case ".gif", ".mp4", ".webm", ".jpg", ".jpeg", ".png", ".webp":
		return ext
	default:
		return def
	}
}

const (
	maxBackgroundTextBatch    = 16
	maxBackgroundVisualBatch  = 12 // frames per gpu-worker call
	maxBackgroundAudioBatch   = 2  // tracks per gpu-worker call
	maxTransientMapEntries    = 1024
	maxBatchConsecutiveErrors = 5
	batchErrorRetryDelay      = 5 * time.Second
	maxDailyBatchDuration     = 2 * time.Hour
)

// NextDailyBatchUTC returns the next 00:00:00 UTC strictly after now.
func NextDailyBatchUTC(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

// Worker runs daily 00:00 UTC 3-channel batch embedding via cubus.sh's centralized gpu-worker.
type Worker struct {
	store       Store
	gpu         gpuclient.Embedder
	media       MediaClient
	cfg         config.Config
	nowFn       func() time.Time
	keyframesFn func(ctx context.Context, data []byte, suffix string, maxFrames int, timeout time.Duration) ([][]byte, error)
	audioFn     func(ctx context.Context, data []byte, suffix string, sampleRate, maxDur int, timeout time.Duration) ([]byte, error)

	batchActive atomic.Bool

	mu              sync.RWMutex
	running         bool
	activeChannel   *string
	stickyChannel   string
	gpuStatus       string
	lastError       string
	lastCycleAt     *time.Time
	transientVisual map[int64]int
	transientAudio  map[int64]int

	cancel context.CancelFunc
	done   chan struct{}
}

// IsBatchActive reports whether the daily 00:00 UTC batch embedding window is currently running.
func (w *Worker) IsBatchActive() bool {
	if w == nil {
		return false
	}
	return w.batchActive.Load()
}

func NewWorker(store Store, gpu gpuclient.Embedder, mediaClient MediaClient, cfg config.Config) *Worker {
	gpuStatus := "gpu_worker_unavailable"
	if gpu != nil && gpu.Available() {
		gpuStatus = "configured"
	}
	return &Worker{
		store:           store,
		gpu:             gpu,
		media:           mediaClient,
		cfg:             cfg,
		nowFn:           func() time.Time { return time.Now().UTC() },
		keyframesFn:     media.ExtractKeyframesFromBytes,
		audioFn:         media.ExtractAudioWaveform,
		gpuStatus:       gpuStatus,
		transientVisual: make(map[int64]int),
		transientAudio:  make(map[int64]int),
	}
}

func (w *Worker) Status() models.EmbedderStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	var ch *string
	if w.activeChannel != nil {
		cp := *w.activeChannel
		ch = &cp
	}
	var lastCycle *time.Time
	if w.lastCycleAt != nil {
		cp := *w.lastCycleAt
		lastCycle = &cp
	}
	return models.EmbedderStatus{
		Running:         w.running,
		ActiveChannel:   ch,
		GPUWorkerStatus: w.gpuStatus,
		LastError:       w.lastError,
		LastCycleAt:     lastCycle,
	}
}

func (w *Worker) setActiveChannel(ch string) {
	w.mu.Lock()
	if ch == "" {
		w.activeChannel = nil
	} else {
		cp := ch
		w.activeChannel = &cp
	}
	w.mu.Unlock()
}

func (w *Worker) setGPUHealthy() {
	w.mu.Lock()
	w.gpuStatus = "ok"
	w.lastError = ""
	w.mu.Unlock()
}

func (w *Worker) recordTransientFailure(isAudio bool, appID int64) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.transientVisual
	if isAudio {
		m = w.transientAudio
	}
	if len(m) >= maxTransientMapEntries {
		clear(m)
	}
	m[appID]++
	return m[appID]
}

func (w *Worker) clearTransientFailure(isAudio bool, appID int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if isAudio {
		delete(w.transientAudio, appID)
	} else {
		delete(w.transientVisual, appID)
	}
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
	w.activeChannel = nil
	w.mu.Unlock()
}

func (w *Worker) runLoop(ctx context.Context) {
	defer func() {
		w.mu.Lock()
		w.running = false
		w.activeChannel = nil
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
		now := w.nowFn()
		nextRun := NextDailyBatchUTC(now)
		wait := nextRun.Sub(now)
		if wait < time.Second {
			wait = time.Second
		}
		slog.Info("embedder sleeping until next daily UTC batch", "next_run_utc", nextRun.Format(time.RFC3339))

		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}

		w.RunDailyBatch(ctx)
	}
}

// RunDailyBatch pauses live MCP via batchActive and drains all pending text/visual/audio
// embeddings at top GPU priority, then returns the service to idle until the next 00:00 UTC.
func (w *Worker) RunDailyBatch(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	rt, err := w.store.GetRuntimeSettings(ctx)
	if err != nil {
		slog.Warn("daily batch skipped: runtime settings error", "err", safeText(err.Error(), 200))
		return 0
	}
	if !rt.EmbedderEnabled {
		slog.Info("daily batch skipped: embedder disabled in runtime settings")
		return 0
	}
	if w.gpu == nil || !w.gpu.Available() {
		w.mu.Lock()
		w.gpuStatus = "gpu_worker_unavailable"
		w.lastError = "gpu_worker_unavailable"
		w.mu.Unlock()
		slog.Warn("daily batch skipped: gpu-worker unavailable")
		return 0
	}

	started := w.nowFn()
	w.batchActive.Store(true)
	defer func() {
		w.batchActive.Store(false)
		w.mu.Lock()
		w.stickyChannel = ""
		w.mu.Unlock()
		w.setActiveChannel("")
	}()

	slog.Info("starting daily 00:00 UTC batch embedding (MCP paused, GPU priority=critical)")
	totalProcessed := 0
	consecutiveErrors := 0

	for {
		if ctx.Err() != nil {
			break
		}
		if w.nowFn().Sub(started) >= maxDailyBatchDuration {
			slog.Warn("daily batch reached max duration ceiling; resuming MCP", "processed", totalProcessed)
			break
		}

		processed, err := w.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			msg := safeText(err.Error(), 300)
			w.mu.Lock()
			if errors.Is(err, gpuclient.ErrGPUWorkerUnavailable) {
				w.gpuStatus = "gpu_worker_unavailable"
				w.lastError = "gpu_worker_unavailable"
			} else {
				w.lastError = msg
			}
			w.activeChannel = nil
			w.mu.Unlock()

			consecutiveErrors++
			slog.Warn("daily batch cycle error", "attempt", consecutiveErrors, "err", msg)
			if consecutiveErrors >= maxBatchConsecutiveErrors {
				slog.Warn("daily batch aborting after consecutive errors; resuming MCP", "processed", totalProcessed)
				break
			}
			t := time.NewTimer(batchErrorRetryDelay)
			select {
			case <-ctx.Done():
				t.Stop()
				return totalProcessed
			case <-t.C:
			}
			continue
		}

		consecutiveErrors = 0
		now := w.nowFn()
		w.mu.Lock()
		w.lastCycleAt = &now
		if processed > 0 {
			w.lastError = ""
		}
		w.mu.Unlock()

		if processed == 0 {
			break
		}
		totalProcessed += processed
	}

	slog.Info("daily 00:00 UTC batch embedding finished; resuming MCP",
		"processed", totalProcessed,
		"duration", w.nowFn().Sub(started).Round(time.Millisecond).String(),
	)
	return totalProcessed
}

// RunOnce processes at most one channel batch (Text, Visual, or Audio).
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	rt, err := w.store.GetRuntimeSettings(ctx)
	if err != nil {
		return 0, err
	}
	if !rt.EmbedderEnabled {
		w.setActiveChannel("")
		return 0, nil
	}
	if w.gpu == nil || !w.gpu.Available() {
		w.mu.Lock()
		w.gpuStatus = "gpu_worker_unavailable"
		w.lastError = "gpu_worker_unavailable"
		w.activeChannel = nil
		w.mu.Unlock()
		return 0, gpuclient.ErrGPUWorkerUnavailable
	}

	// Stick to the currently active channel until its queue drains so that
	// concurrent crawler completions (1 game every few seconds) do not cause
	// Text <-> Visual <-> Audio model-swap ping-pong on gpu-worker.
	order := []string{"text", "visual", "audio"}
	w.mu.RLock()
	sticky := w.stickyChannel
	w.mu.RUnlock()
	switch sticky {
	case "visual":
		order = []string{"visual", "audio", "text"}
	case "audio":
		order = []string{"audio", "text", "visual"}
	}

	for _, ch := range order {
		var (
			n   int
			err error
		)
		switch ch {
		case "text":
			n, err = w.processTextBatch(ctx)
		case "visual":
			n, err = w.processVisualBatch(ctx)
		case "audio":
			n, err = w.processAudioBatch(ctx)
		}
		if err != nil {
			return n, err
		}
		if n > 0 {
			w.mu.Lock()
			w.stickyChannel = ch
			w.mu.Unlock()
			return n, nil
		}
	}
	w.mu.Lock()
	w.stickyChannel = ""
	w.mu.Unlock()
	w.setActiveChannel("")
	return 0, nil
}

func (w *Worker) processTextBatch(ctx context.Context) (int, error) {
	limit := w.cfg.EmbedderTextBatchSize
	if limit <= 0 || limit > maxBackgroundTextBatch {
		limit = maxBackgroundTextBatch
	}
	rows, err := w.store.ListPendingTextTitles(ctx, limit)
	if err != nil || len(rows) == 0 {
		return 0, err
	}

	docs := make([]string, len(rows))
	for i, row := range rows {
		docs[i] = BuildTitleTextDocument(row, 4000)
	}

	w.setActiveChannel("text")
	vectors := make([][]float32, 0, len(docs))
	for start := 0; start < len(docs); start += maxBackgroundTextBatch {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := min(start+maxBackgroundTextBatch, len(docs))
		chunkVecs, err := w.gpu.EmbedText(ctx, docs[start:end], gpuclient.PriorityCritical)
		if err != nil {
			return 0, err
		}
		w.setGPUHealthy()
		vectors = append(vectors, chunkVecs...)
	}

	textModel, _, _ := w.gpu.ModelIDs()
	records := make([]TextVectorRecord, 0, len(rows))
	for i, row := range rows {
		lit, err := db.FormatHalfvec(vectors[i], db.TextEmbeddingDim)
		if err != nil {
			return 0, err
		}
		records = append(records, TextVectorRecord{
			AppID:     row.AppID,
			ModelID:   textModel,
			VectorLit: lit,
		})
	}
	if err := w.store.SaveTextEmbeddings(ctx, records); err != nil {
		return 0, err
	}
	return len(rows), nil
}

type frameCandidate struct {
	appID      int64
	frameKind  string
	frameURL   string
	frameIndex int
	jpegBytes  []byte
}

func (w *Worker) processVisualBatch(ctx context.Context) (int, error) {
	rows, err := w.store.ListPendingVisualTitles(ctx, w.cfg.EmbedderVisualBatchSize)
	if err != nil || len(rows) == 0 {
		return 0, err
	}

	w.setActiveChannel("visual")
	maxFrames := w.cfg.MaxVisualFramesPerTitle
	candidates := make([]frameCandidate, 0, len(rows)*maxFrames)
	appIDsWithFrames := make([]int64, 0, len(rows))
	completedAppIDs := make([]int64, 0, len(rows))
	var lastTransientErr error

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		collected := 0
		hadTransientErr := false

		screenshots := row.Screenshots
		if len(screenshots) == 0 && row.HeaderImageURL != "" {
			screenshots = []string{row.HeaderImageURL}
		}

		for _, rawURL := range screenshots {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if collected >= maxFrames {
				break
			}
			safeURL := media.NormalizeSteamMediaURL(rawURL)
			if safeURL == "" {
				continue
			}
			raw, _, fetchErr := w.media.FetchBytes(ctx, safeURL, w.cfg.MediaMaxBytes)
			if fetchErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if media.IsPermanentMediaError(fetchErr) {
					continue
				}
				hadTransientErr = true
				lastTransientErr = fetchErr
				continue
			}
			prep, decErr := media.PrepareVisualImage(raw, media.MaxVisualEdgePx, media.MaxEncodedVisualBytes)
			if decErr != nil {
				continue
			}
			candidates = append(candidates, frameCandidate{
				appID:      row.AppID,
				frameKind:  "screenshot",
				frameURL:   safeURL,
				frameIndex: 0,
				jpegBytes:  prep.JPEGBytes,
			})
			collected++
		}

		for _, rawGIF := range row.InlineGIFs {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if collected >= maxFrames {
				break
			}
			safeURL := media.NormalizeSteamMediaURL(rawGIF)
			if safeURL == "" {
				continue
			}
			raw, _, fetchErr := w.media.FetchBytes(ctx, safeURL, w.cfg.MediaMaxBytes)
			if fetchErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if media.IsPermanentMediaError(fetchErr) {
					continue
				}
				hadTransientErr = true
				lastTransientErr = fetchErr
				continue
			}
			frames, extErr := w.keyframesFn(ctx, raw, suffixFromURL(safeURL, ".gif"), min(2, maxFrames-collected), media.FFmpegTimeout)
			if extErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if !media.IsPermanentMediaError(extErr) {
					hadTransientErr = true
					lastTransientErr = extErr
				}
				continue
			}
			for idx, fb := range frames {
				candidates = append(candidates, frameCandidate{
					appID:      row.AppID,
					frameKind:  "gif",
					frameURL:   safeURL,
					frameIndex: idx,
					jpegBytes:  fb,
				})
				collected++
			}
		}

		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if microURL := media.NormalizeSteamMediaURL(row.MicrotrailerURL); microURL != "" && collected < maxFrames {
			raw, _, fetchErr := w.media.FetchBytes(ctx, microURL, w.cfg.MediaMaxBytes)
			if fetchErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if !media.IsPermanentMediaError(fetchErr) {
					hadTransientErr = true
					lastTransientErr = fetchErr
				}
			} else {
				frames, extErr := w.keyframesFn(ctx, raw, suffixFromURL(microURL, ".mp4"), min(3, maxFrames-collected), media.FFmpegTimeout)
				if extErr != nil {
					if ctx.Err() != nil {
						return 0, ctx.Err()
					}
					if !media.IsPermanentMediaError(extErr) {
						hadTransientErr = true
						lastTransientErr = extErr
					}
				} else {
					for idx, fb := range frames {
						candidates = append(candidates, frameCandidate{
							appID:      row.AppID,
							frameKind:  "microtrailer",
							frameURL:   microURL,
							frameIndex: idx,
							jpegBytes:  fb,
						})
						collected++
					}
				}
			}
		}

		if collected > 0 {
			w.clearTransientFailure(false, row.AppID)
			appIDsWithFrames = append(appIDsWithFrames, row.AppID)
			completedAppIDs = append(completedAppIDs, row.AppID)
		} else if !hadTransientErr {
			w.clearTransientFailure(false, row.AppID)
			completedAppIDs = append(completedAppIDs, row.AppID)
		} else {
			// Never mark visual_embedded_at = NOW() on transient media/ffmpeg errors.
			attempts := w.recordTransientFailure(false, row.AppID)
			slog.Warn("deferring visual embedding after transient media error", "appid", row.AppID, "attempts", attempts, "err", safeText(lastTransientErr.Error(), 200))
		}
	}

	if len(completedAppIDs) == 0 {
		if lastTransientErr != nil {
			return 0, lastTransientErr
		}
		return 0, nil
	}

	var records []VisualVectorRecord
	if len(candidates) > 0 {
		imgs := make([][]byte, len(candidates))
		for i, c := range candidates {
			imgs[i] = c.jpegBytes
		}
		vectors := make([][]float32, 0, len(imgs))
		for start := 0; start < len(imgs); start += maxBackgroundVisualBatch {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			end := min(start+maxBackgroundVisualBatch, len(imgs))
			chunkVecs, err := w.gpu.EmbedImages(ctx, imgs[start:end], gpuclient.PriorityCritical)
			if err != nil {
				return 0, err
			}
			w.setGPUHealthy()
			vectors = append(vectors, chunkVecs...)
		}
		_, visualModel, _ := w.gpu.ModelIDs()
		records = make([]VisualVectorRecord, 0, len(candidates))
		for i, c := range candidates {
			lit, err := db.FormatHalfvec(vectors[i], db.VisualEmbeddingDim)
			if err != nil {
				return 0, err
			}
			records = append(records, VisualVectorRecord{
				AppID:      c.appID,
				FrameKind:  c.frameKind,
				FrameURL:   c.frameURL,
				FrameIndex: c.frameIndex,
				ModelID:    visualModel,
				VectorLit:  lit,
			})
		}
	}

	if err := w.store.SaveVisualEmbeddings(ctx, appIDsWithFrames, completedAppIDs, records); err != nil {
		return 0, err
	}
	return len(completedAppIDs), nil
}

type audioCandidate struct {
	appID     int64
	sourceURL string
	pcmBytes  []byte
}

func (w *Worker) processAudioBatch(ctx context.Context) (int, error) {
	limit := w.cfg.EmbedderAudioBatchSize
	if limit <= 0 || limit > maxBackgroundAudioBatch {
		limit = maxBackgroundAudioBatch
	}
	rows, err := w.store.ListPendingAudioTitles(ctx, limit)
	if err != nil || len(rows) == 0 {
		return 0, err
	}

	w.setActiveChannel("audio")
	candidates := make([]audioCandidate, 0, len(rows))
	completedAppIDs := make([]int64, 0, len(rows))
	var lastTransientErr error

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		sources := []string{
			media.NormalizeSteamMediaURL(row.TrailerHLSURL),
			media.NormalizeSteamMediaURL(row.MicrotrailerURL),
		}
		var pcm []byte
		var usedURL string
		hadTransientErr := false

		for _, cand := range sources {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if cand == "" {
				continue
			}
			var raw []byte
			var suffix string
			var fetchErr error
			low := strings.ToLower(cand)
			if strings.HasSuffix(low, ".m3u8") || strings.Contains(low, ".m3u8?") {
				raw, fetchErr = w.media.FetchHLSSampleBytes(ctx, cand, 3, w.cfg.MediaMaxBytes)
				suffix = ".ts"
			} else {
				raw, _, fetchErr = w.media.FetchBytes(ctx, cand, w.cfg.MediaMaxBytes)
				suffix = suffixFromURL(cand, ".mp4")
			}
			if fetchErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if media.IsPermanentMediaError(fetchErr) {
					continue
				}
				hadTransientErr = true
				lastTransientErr = fetchErr
				continue
			}
			extracted, extErr := w.audioFn(ctx, raw, suffix, gpuclient.CLAPSampleRate, w.cfg.AudioMaxDurationSeconds, media.FFmpegTimeout)
			if extErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				if !media.IsPermanentMediaError(extErr) {
					hadTransientErr = true
					lastTransientErr = extErr
				}
				continue
			}
			pcm = extracted
			usedURL = cand
			break
		}

		if len(pcm) > 0 {
			w.clearTransientFailure(true, row.AppID)
			candidates = append(candidates, audioCandidate{appID: row.AppID, sourceURL: usedURL, pcmBytes: pcm})
			completedAppIDs = append(completedAppIDs, row.AppID)
		} else if !hadTransientErr {
			w.clearTransientFailure(true, row.AppID)
			completedAppIDs = append(completedAppIDs, row.AppID)
		} else {
			// Never mark audio_embedded_at = NOW() on transient media/ffmpeg errors.
			attempts := w.recordTransientFailure(true, row.AppID)
			slog.Warn("deferring audio embedding after transient media error", "appid", row.AppID, "attempts", attempts, "err", safeText(lastTransientErr.Error(), 200))
		}
	}

	if len(completedAppIDs) == 0 {
		if lastTransientErr != nil {
			return 0, lastTransientErr
		}
		return 0, nil
	}

	var records []AudioVectorRecord
	if len(candidates) > 0 {
		waveforms := make([][]byte, len(candidates))
		for i, c := range candidates {
			waveforms[i] = c.pcmBytes
		}
		vectors := make([][]float32, 0, len(waveforms))
		for start := 0; start < len(waveforms); start += maxBackgroundAudioBatch {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			end := min(start+maxBackgroundAudioBatch, len(waveforms))
			chunkVecs, err := w.gpu.EmbedAudio(ctx, waveforms[start:end], gpuclient.CLAPSampleRate, gpuclient.PriorityCritical)
			if err != nil {
				return 0, err
			}
			w.setGPUHealthy()
			vectors = append(vectors, chunkVecs...)
		}
		_, _, audioModel := w.gpu.ModelIDs()
		records = make([]AudioVectorRecord, 0, len(candidates))
		for i, c := range candidates {
			lit, err := db.FormatHalfvec(vectors[i], db.AudioEmbeddingDim)
			if err != nil {
				return 0, err
			}
			records = append(records, AudioVectorRecord{
				AppID:     c.appID,
				SourceURL: c.sourceURL,
				ModelID:   audioModel,
				VectorLit: lit,
			})
		}
	}

	if err := w.store.SaveAudioEmbeddings(ctx, completedAppIDs, records); err != nil {
		return 0, err
	}
	return len(completedAppIDs), nil
}

// PGStore implements embedder.Store against *db.Database.
type PGStore struct {
	db *db.Database
}

func NewPGStore(database *db.Database) *PGStore {
	return &PGStore{db: database}
}

func (s *PGStore) GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error) {
	return s.db.GetRuntimeSettings(ctx)
}

func (s *PGStore) ListPendingTextTitles(ctx context.Context, limit int) ([]TextTitleRow, error) {
	rows, err := s.db.Pool().Query(ctx,
		`SELECT t.appid, t.name, t.name_ko, t.short_description, t.short_description_ko,
		        t.about_the_game, t.genres, t.developers
		 FROM titles t
		 JOIN crawl_state cs ON cs.appid = t.appid
		 WHERE cs.details_synced_at IS NOT NULL
		   AND cs.text_embedded_at IS NULL
		 ORDER BY t.appid ASC
		 LIMIT $1`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []TextTitleRow
	var appIDs []int64
	idxByApp := make(map[int64]int)
	for rows.Next() {
		var r TextTitleRow
		var genresRaw, devsRaw []byte
		if err := rows.Scan(&r.AppID, &r.Name, &r.NameKO, &r.ShortDescription, &r.ShortDescriptionKO, &r.AboutTheGame, &genresRaw, &devsRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(genresRaw, &r.Genres)
		_ = json.Unmarshal(devsRaw, &r.Developers)
		idxByApp[r.AppID] = len(result)
		appIDs = append(appIDs, r.AppID)
		result = append(result, r)
	}
	if err := rows.Err(); err != nil || len(result) == 0 {
		return result, err
	}

	tagRows, err := s.db.Pool().Query(ctx,
		`SELECT tt.appid, tg.name_en, tg.name_ko
		 FROM title_tags tt
		 JOIN tags tg ON tg.tag_id = tt.tag_id
		 WHERE tt.appid = ANY($1)
		 ORDER BY tt.weight DESC`,
		appIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending text tags: %w", err)
	}
	for tagRows.Next() {
		var aid int64
		var en, ko string
		if err := tagRows.Scan(&aid, &en, &ko); err != nil {
			tagRows.Close()
			return nil, fmt.Errorf("scan pending text tag: %w", err)
		}
		if idx, ok := idxByApp[aid]; ok {
			if en != "" {
				result[idx].TagNames = append(result[idx].TagNames, en)
			}
			if ko != "" {
				result[idx].TagNames = append(result[idx].TagNames, ko)
			}
		}
	}
	tagRows.Close()
	if err := tagRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending text tags: %w", err)
	}

	revRows, err := s.db.Pool().Query(ctx,
		`SELECT appid, review_text
		 FROM (
		     SELECT appid, review_text,
		            ROW_NUMBER() OVER (PARTITION BY appid ORDER BY votes_up DESC) AS rn
		     FROM reviews
		     WHERE appid = ANY($1)
		 ) sub
		 WHERE rn <= 6`,
		appIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending text reviews: %w", err)
	}
	for revRows.Next() {
		var aid int64
		var txt string
		if err := revRows.Scan(&aid, &txt); err != nil {
			revRows.Close()
			return nil, fmt.Errorf("scan pending text review: %w", err)
		}
		if idx, ok := idxByApp[aid]; ok {
			result[idx].ReviewSnippets = append(result[idx].ReviewSnippets, txt)
		}
	}
	revRows.Close()
	if err := revRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending text reviews: %w", err)
	}

	achRows, err := s.db.Pool().Query(ctx,
		`SELECT appid, display_name FROM achievements WHERE appid = ANY($1)`,
		appIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending text achievements: %w", err)
	}
	for achRows.Next() {
		var aid int64
		var name string
		if err := achRows.Scan(&aid, &name); err != nil {
			achRows.Close()
			return nil, fmt.Errorf("scan pending text achievement: %w", err)
		}
		if idx, ok := idxByApp[aid]; ok && name != "" {
			result[idx].AchievementNames = append(result[idx].AchievementNames, name)
		}
	}
	achRows.Close()
	if err := achRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending text achievements: %w", err)
	}

	return result, nil
}

func rollbackWithTimeout(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}

func (s *PGStore) SaveTextEmbeddings(ctx context.Context, records []TextVectorRecord) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, rec := range records {
		if _, err := tx.Exec(ctx,
			`INSERT INTO title_embeddings_text (appid, model_id, embedding, updated_at)
			 VALUES ($1, $2, $3::halfvec, NOW())
			 ON CONFLICT (appid) DO UPDATE
			   SET model_id = EXCLUDED.model_id,
			       embedding = EXCLUDED.embedding,
			       updated_at = NOW()`,
			rec.AppID, rec.ModelID, rec.VectorLit,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE crawl_state SET text_embedded_at = NOW() WHERE appid = $1", rec.AppID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PGStore) ListPendingVisualTitles(ctx context.Context, limit int) ([]VisualTitleRow, error) {
	rows, err := s.db.Pool().Query(ctx,
		`SELECT t.appid, t.header_image_url, t.screenshots_json, t.inline_gifs_json, t.microtrailer_url
		 FROM titles t
		 JOIN crawl_state cs ON cs.appid = t.appid
		 WHERE cs.details_synced_at IS NOT NULL
		   AND cs.visual_embedded_at IS NULL
		 ORDER BY t.appid ASC
		 LIMIT $1`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []VisualTitleRow
	for rows.Next() {
		var r VisualTitleRow
		var ssRaw, gifRaw []byte
		if err := rows.Scan(&r.AppID, &r.HeaderImageURL, &ssRaw, &gifRaw, &r.MicrotrailerURL); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(ssRaw, &r.Screenshots)
		_ = json.Unmarshal(gifRaw, &r.InlineGIFs)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PGStore) SaveVisualEmbeddings(ctx context.Context, appIDsWithFrames []int64, completedAppIDs []int64, records []VisualVectorRecord) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, aid := range appIDsWithFrames {
		if _, err := tx.Exec(ctx, "DELETE FROM title_embeddings_visual WHERE appid = $1", aid); err != nil {
			return err
		}
	}
	for _, rec := range records {
		if _, err := tx.Exec(ctx,
			`INSERT INTO title_embeddings_visual (appid, frame_kind, frame_url, frame_index, model_id, embedding, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6::halfvec, NOW())
			 ON CONFLICT (appid, frame_kind, frame_url, frame_index) DO UPDATE
			   SET model_id = EXCLUDED.model_id,
			       embedding = EXCLUDED.embedding,
			       updated_at = NOW()`,
			rec.AppID, rec.FrameKind, rec.FrameURL, rec.FrameIndex, rec.ModelID, rec.VectorLit,
		); err != nil {
			return err
		}
	}
	for _, aid := range completedAppIDs {
		if _, err := tx.Exec(ctx, "UPDATE crawl_state SET visual_embedded_at = NOW() WHERE appid = $1", aid); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PGStore) ListPendingAudioTitles(ctx context.Context, limit int) ([]AudioTitleRow, error) {
	rows, err := s.db.Pool().Query(ctx,
		`SELECT t.appid, t.microtrailer_url, t.trailer_hls_url
		 FROM titles t
		 JOIN crawl_state cs ON cs.appid = t.appid
		 WHERE cs.details_synced_at IS NOT NULL
		   AND cs.audio_embedded_at IS NULL
		 ORDER BY t.appid ASC
		 LIMIT $1`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AudioTitleRow
	for rows.Next() {
		var r AudioTitleRow
		if err := rows.Scan(&r.AppID, &r.MicrotrailerURL, &r.TrailerHLSURL); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PGStore) SaveAudioEmbeddings(ctx context.Context, completedAppIDs []int64, records []AudioVectorRecord) error {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackWithTimeout(ctx, tx)

	for _, rec := range records {
		if _, err := tx.Exec(ctx,
			`INSERT INTO title_embeddings_audio (appid, source_url, model_id, embedding, updated_at)
			 VALUES ($1, $2, $3, $4::halfvec, NOW())
			 ON CONFLICT (appid) DO UPDATE
			   SET source_url = EXCLUDED.source_url,
			       model_id = EXCLUDED.model_id,
			       embedding = EXCLUDED.embedding,
			       updated_at = NOW()`,
			rec.AppID, rec.SourceURL, rec.ModelID, rec.VectorLit,
		); err != nil {
			return err
		}
	}
	for _, aid := range completedAppIDs {
		if _, err := tx.Exec(ctx, "UPDATE crawl_state SET audio_embedded_at = NOW() WHERE appid = $1", aid); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
