package embedder

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
)

type fakeGPU struct {
	available       bool
	lastPrio        gpuclient.Priority
	textCalls       int
	imageCalls      int
	audioCalls      int
	maxTextBatch    int
	maxImageBatch   int
	maxAudioBatch   int
}

func (f *fakeGPU) Available() bool { return f.available }
func (f *fakeGPU) ModelIDs() (string, string, string) { return "bge-m3", "siglip2", "clap" }
func (f *fakeGPU) EmbedText(_ context.Context, texts []string, p gpuclient.Priority) ([][]float32, error) {
	f.lastPrio = p
	f.textCalls++
	if len(texts) > f.maxTextBatch {
		f.maxTextBatch = len(texts)
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, db.TextEmbeddingDim)
		out[i][0] = 0.5
	}
	return out, nil
}
func (f *fakeGPU) EmbedImageText(context.Context, []string, gpuclient.Priority) ([][]float32, error) {
	return nil, nil
}
func (f *fakeGPU) EmbedImages(_ context.Context, imgs [][]byte, p gpuclient.Priority) ([][]float32, error) {
	f.lastPrio = p
	f.imageCalls++
	if len(imgs) > f.maxImageBatch {
		f.maxImageBatch = len(imgs)
	}
	out := make([][]float32, len(imgs))
	for i := range out {
		out[i] = make([]float32, db.VisualEmbeddingDim)
		out[i][0] = 0.25
	}
	return out, nil
}
func (f *fakeGPU) EmbedAudioText(context.Context, []string, gpuclient.Priority) ([][]float32, error) {
	return nil, nil
}
func (f *fakeGPU) EmbedAudio(_ context.Context, wfs [][]byte, _ int, p gpuclient.Priority) ([][]float32, error) {
	f.lastPrio = p
	f.audioCalls++
	if len(wfs) > f.maxAudioBatch {
		f.maxAudioBatch = len(wfs)
	}
	out := make([][]float32, len(wfs))
	for i := range out {
		out[i] = make([]float32, db.AudioEmbeddingDim)
		out[i][0] = 0.75
	}
	return out, nil
}

type fakeMedia struct {
	jpegBytes []byte
}

func (m *fakeMedia) FetchBytes(context.Context, string, int64) ([]byte, string, error) {
	return m.jpegBytes, "image/jpeg", nil
}
func (m *fakeMedia) FetchHLSSampleBytes(context.Context, string, int, int64) ([]byte, error) {
	return []byte("fake-ts"), nil
}

type fakeEmbedStore struct {
	rt           models.RuntimeSettings
	textPending  []TextTitleRow
	visPending   []VisualTitleRow
	audPending   []AudioTitleRow
	savedText    []TextVectorRecord
	savedVis     []VisualVectorRecord
	savedAud     []AudioVectorRecord
	completedVis []int64
	completedAud []int64
	lastTextLim  int
	lastAudLim   int
}

func (s *fakeEmbedStore) GetRuntimeSettings(context.Context) (models.RuntimeSettings, error) {
	return s.rt, nil
}
func (s *fakeEmbedStore) ListPendingTextTitles(_ context.Context, limit int) ([]TextTitleRow, error) {
	s.lastTextLim = limit
	out := s.textPending
	s.textPending = nil
	return out, nil
}
func (s *fakeEmbedStore) SaveTextEmbeddings(_ context.Context, recs []TextVectorRecord) error {
	s.savedText = append(s.savedText, recs...)
	return nil
}
func (s *fakeEmbedStore) ListPendingVisualTitles(context.Context, int) ([]VisualTitleRow, error) {
	out := s.visPending
	s.visPending = nil
	return out, nil
}
func (s *fakeEmbedStore) SaveVisualEmbeddings(_ context.Context, _ []int64, completed []int64, recs []VisualVectorRecord) error {
	s.completedVis = append(s.completedVis, completed...)
	s.savedVis = append(s.savedVis, recs...)
	return nil
}
func (s *fakeEmbedStore) ListPendingAudioTitles(_ context.Context, limit int) ([]AudioTitleRow, error) {
	s.lastAudLim = limit
	out := s.audPending
	s.audPending = nil
	return out, nil
}
func (s *fakeEmbedStore) SaveAudioEmbeddings(_ context.Context, completed []int64, recs []AudioVectorRecord) error {
	s.completedAud = append(s.completedAud, completed...)
	s.savedAud = append(s.savedAud, recs...)
	return nil
}

func makeSampleJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.RGBA{R: 80, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEmbedderWorkerThreeChannelsAndDegradation(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()

	// 1. Degrades cleanly when GPU worker is unavailable.
	unavailStore := &fakeEmbedStore{rt: models.RuntimeSettings{EmbedderEnabled: true}}
	unavailWorker := NewWorker(unavailStore, &fakeGPU{available: false}, &fakeMedia{}, cfg)
	if _, err := unavailWorker.RunOnce(ctx); !errors.Is(err, gpuclient.ErrGPUWorkerUnavailable) {
		t.Fatalf("expected ErrGPUWorkerUnavailable, got %v", err)
	}
	if st := unavailWorker.Status(); st.GPUWorkerStatus != "gpu_worker_unavailable" {
		t.Fatalf("unexpected gpu status: %+v", st)
	}

	// 2. Runs Text -> Visual -> Audio with PriorityCritical.
	gpu := &fakeGPU{available: true}
	store := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
		textPending: []TextTitleRow{{
			AppID:            10,
			Name:             "Hollow Knight",
			NameKO:           "할로우 나이트",
			ShortDescription: "Explore Hallownest",
			TagNames:         []string{"Metroidvania"},
		}},
		visPending: []VisualTitleRow{{
			AppID:       10,
			Screenshots: []string{"https://shared.fastly.steamstatic.com/ss1.jpg"},
		}},
		audPending: []AudioTitleRow{{
			AppID:         10,
			TrailerHLSURL: "https://video.fastly.steamstatic.com/trailer.m3u8",
		}},
	}
	worker := NewWorker(store, gpu, &fakeMedia{jpegBytes: makeSampleJPEG(t)}, cfg)
	worker.audioFn = func(context.Context, []byte, string, int, int, time.Duration) ([]byte, error) {
		return []byte{0, 0, 0, 0, 0, 0, 0x80, 0x3f}, nil
	}

	for step := range 3 {
		n, err := worker.RunOnce(ctx)
		if err != nil || n != 1 {
			t.Fatalf("step %d failed: n=%d err=%v", step, n, err)
		}
		if gpu.lastPrio != gpuclient.PriorityCritical {
			t.Fatalf("expected PriorityCritical for daily batch embedder, got %s", gpu.lastPrio)
		}
	}
	if len(store.savedText) != 1 || len(store.savedVis) != 1 || len(store.savedAud) != 1 {
		t.Fatalf("expected 1 saved per channel, got text=%d vis=%d aud=%d", len(store.savedText), len(store.savedVis), len(store.savedAud))
	}
}

type failingMedia struct {
	err error
}

func (m failingMedia) FetchBytes(context.Context, string, int64) ([]byte, string, error) {
	return nil, "", m.err
}
func (m failingMedia) FetchHLSSampleBytes(context.Context, string, int, int64) ([]byte, error) {
	return nil, m.err
}

func TestEmbedderPermanentMediaErrorsDoNotStarveQueue(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()

	// Initial gpuStatus when GPU_WORKER_URL unset should already be gpu_worker_unavailable.
	unavail := NewWorker(&fakeEmbedStore{}, &fakeGPU{available: false}, failingMedia{}, cfg)
	if st := unavail.Status(); st.GPUWorkerStatus != "gpu_worker_unavailable" {
		t.Fatalf("expected initial gpu_worker_unavailable, got %q", st.GPUWorkerStatus)
	}

	// Permanent media failures (ErrMediaTooLarge, ErrMediaSecurity, ErrMediaPermanent) mark titles complete immediately.
	for _, permErr := range []error{media.ErrMediaTooLarge, media.ErrMediaSecurity, media.ErrMediaPermanent} {
		store := &fakeEmbedStore{
			rt: models.RuntimeSettings{EmbedderEnabled: true},
			visPending: []VisualTitleRow{{
				AppID:       42,
				Screenshots: []string{"https://shared.fastly.steamstatic.com/oversized.png"},
			}},
			audPending: []AudioTitleRow{{
				AppID:           42,
				MicrotrailerURL: "https://video.fastly.steamstatic.com/oversized.mp4",
			}},
		}
		w := NewWorker(store, &fakeGPU{available: true}, failingMedia{err: permErr}, cfg)
		nVis, err := w.RunOnce(ctx)
		if err != nil || nVis != 1 {
			t.Fatalf("visual permanent error %v should advance queue (n=%d err=%v)", permErr, nVis, err)
		}
		nAud, err := w.RunOnce(ctx)
		if err != nil || nAud != 1 {
			t.Fatalf("audio permanent error %v should advance queue (n=%d err=%v)", permErr, nAud, err)
		}
	}

	// Transient media errors must NEVER permanently mark titles complete; return error so runLoop backs off.
	transientStore := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
	}
	wT := NewWorker(transientStore, &fakeGPU{available: true}, failingMedia{err: errors.New("temporary 503")}, cfg)
	for attempt := 1; attempt <= 5; attempt++ {
		transientStore.visPending = []VisualTitleRow{{
			AppID:       99,
			Screenshots: []string{"https://shared.fastly.steamstatic.com/flaky.jpg"},
		}}
		n, err := wT.RunOnce(ctx)
		if err == nil {
			t.Fatalf("attempt %d expected transient error for backoff, got nil", attempt)
		}
		if n != 0 {
			t.Fatalf("attempt %d should not mark completed, got n=%d", attempt, n)
		}
	}
	if len(transientStore.completedVis) != 0 {
		t.Fatalf("transient visual errors must never mark visual_embedded_at=NOW(), completed=%v", transientStore.completedVis)
	}

	// Transient ffmpeg error on audio must also return error without marking completed.
	transientAudStore := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
		audPending: []AudioTitleRow{{
			AppID:         100,
			TrailerHLSURL: "https://video.fastly.steamstatic.com/t.m3u8",
		}},
	}
	wAud := NewWorker(transientAudStore, &fakeGPU{available: true}, &fakeMedia{}, cfg)
	wAud.audioFn = func(context.Context, []byte, string, int, int, time.Duration) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}
	if n, err := wAud.RunOnce(ctx); err == nil || n != 0 || len(transientAudStore.completedAud) != 0 {
		t.Fatalf("transient audio ffmpeg error must defer with error: n=%d err=%v completed=%v", n, err, transientAudStore.completedAud)
	}
}

func TestEmbedderBackgroundBatchCapsAndSafeTextAndIdleStatus(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.EmbedderTextBatchSize = 32
	cfg.EmbedderVisualBatchSize = 8
	cfg.EmbedderAudioBatchSize = 8

	// 1. Idle / disabled worker must not claim gpuStatus == "ok" without calling gpu-worker.
	idleStore := &fakeEmbedStore{rt: models.RuntimeSettings{EmbedderEnabled: false}}
	idleWorker := NewWorker(idleStore, &fakeGPU{available: true}, &fakeMedia{}, cfg)
	if _, err := idleWorker.RunOnce(ctx); err != nil {
		t.Fatalf("disabled RunOnce failed: %v", err)
	}
	if st := idleWorker.Status(); st.GPUWorkerStatus == "ok" {
		t.Fatalf("disabled worker must not report gpuStatus=ok, got %q", st.GPUWorkerStatus)
	}

	// 2. Background GPU submission caps: text <= 16, visual <= 12 frames/call, audio <= 2 tracks/call.
	gpu := &fakeGPU{available: true}
	textRows := make([]TextTitleRow, 20)
	for i := range textRows {
		textRows[i] = TextTitleRow{AppID: int64(i + 1), Name: "Game"}
	}
	visRows := make([]VisualTitleRow, 4)
	for i := range visRows {
		visRows[i] = VisualTitleRow{
			AppID: int64(i + 1),
			Screenshots: []string{
				"https://shared.fastly.steamstatic.com/1.jpg",
				"https://shared.fastly.steamstatic.com/2.jpg",
				"https://shared.fastly.steamstatic.com/3.jpg",
				"https://shared.fastly.steamstatic.com/4.jpg",
				"https://shared.fastly.steamstatic.com/5.jpg",
			},
		}
	}
	audRows := make([]AudioTitleRow, 5)
	for i := range audRows {
		audRows[i] = AudioTitleRow{
			AppID:         int64(i + 1),
			TrailerHLSURL: "https://video.fastly.steamstatic.com/t.m3u8",
		}
	}

	store := &fakeEmbedStore{
		rt:          models.RuntimeSettings{EmbedderEnabled: true},
		textPending: textRows,
		visPending:  visRows,
		audPending:  audRows,
	}
	w := NewWorker(store, gpu, &fakeMedia{jpegBytes: makeSampleJPEG(t)}, cfg)
	w.audioFn = func(context.Context, []byte, string, int, int, time.Duration) ([]byte, error) {
		return []byte{0, 0, 0, 0, 0, 0, 0x80, 0x3f}, nil
	}

	for step := range 3 {
		if _, err := w.RunOnce(ctx); err != nil {
			t.Fatalf("step %d failed: %v", step, err)
		}
	}
	if store.lastTextLim != maxBackgroundTextBatch || gpu.maxTextBatch > maxBackgroundTextBatch {
		t.Fatalf("text cap violated: queryLimit=%d maxBatch=%d", store.lastTextLim, gpu.maxTextBatch)
	}
	if gpu.maxImageBatch > maxBackgroundVisualBatch || gpu.imageCalls < 2 {
		t.Fatalf("visual frame cap violated: maxBatch=%d calls=%d", gpu.maxImageBatch, gpu.imageCalls)
	}
	if store.lastAudLim != maxBackgroundAudioBatch || gpu.maxAudioBatch > maxBackgroundAudioBatch || gpu.audioCalls < 3 {
		t.Fatalf("audio cap violated: queryLimit=%d maxBatch=%d calls=%d", store.lastAudLim, gpu.maxAudioBatch, gpu.audioCalls)
	}
	if st := w.Status(); st.GPUWorkerStatus != "ok" {
		t.Fatalf("expected gpuStatus=ok after successful GPU calls, got %q", st.GPUWorkerStatus)
	}

	// 3. Context cancellation inside visual loop aborts immediately without saving.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelStore := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
		visPending: []VisualTitleRow{{
			AppID:       77,
			Screenshots: []string{"https://shared.fastly.steamstatic.com/1.jpg"},
		}},
	}
	wCancel := NewWorker(cancelStore, &fakeGPU{available: true}, &fakeMedia{jpegBytes: makeSampleJPEG(t)}, cfg)
	if _, err := wCancel.RunOnce(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if len(cancelStore.completedVis) != 0 {
		t.Fatal("canceled visual batch must not save")
	}

	// 4. safeText redacts secrets and truncates UTF-8 cleanly by runes.
	rawErr := "GET https://user:pass@example.com/x?token=SECRET_123\n" + strings.Repeat("한", 350)
	sanitized := safeText(rawErr, 300)
	if strings.Contains(sanitized, "SECRET_123") || strings.Contains(sanitized, "user:pass") || strings.Contains(sanitized, "\n") {
		t.Fatalf("safeText did not sanitize properly: %q", sanitized)
	}
	if !utf8.ValidString(sanitized) || len([]rune(sanitized)) > 300 {
		t.Fatalf("safeText broke UTF-8 or rune limit: runes=%d valid=%v", len([]rune(sanitized)), utf8.ValidString(sanitized))
	}
}

func TestNextDailyBatchUTCAndRunDailyBatch(t *testing.T) {
	// NextDailyBatchUTC always returns the next 00:00:00 UTC strictly after now.
	t1 := time.Date(2026, 12, 25, 13, 45, 10, 0, time.UTC)
	want1 := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	if got := NextDailyBatchUTC(t1); !got.Equal(want1) {
		t.Fatalf("NextDailyBatchUTC(%v) = %v, want %v", t1, got, want1)
	}
	// Exact midnight schedules the next day's midnight (never double-fires).
	if got := NextDailyBatchUTC(want1); !got.Equal(want1.AddDate(0, 0, 1)) {
		t.Fatalf("NextDailyBatchUTC(midnight) = %v, want next day midnight", got)
	}

	// RunDailyBatch toggles IsBatchActive during execution, drains all channels, and clears after.
	gpu := &fakeGPU{available: true}
	var sawBatchActive bool
	store := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
		textPending: []TextTitleRow{{
			AppID: 500,
			Name:  "Daily Batch Game",
		}},
		visPending: []VisualTitleRow{{
			AppID:       500,
			Screenshots: []string{"https://shared.fastly.steamstatic.com/s.jpg"},
		}},
	}
	w := NewWorker(store, gpu, &fakeMedia{jpegBytes: makeSampleJPEG(t)}, config.Default())
	w.audioFn = func(context.Context, []byte, string, int, int, time.Duration) ([]byte, error) {
		return []byte{0, 0, 0, 0, 0, 0, 0x80, 0x3f}, nil
	}
	origGPU := w.gpu
	w.gpu = &batchCheckGPU{Embedder: origGPU, check: func() {
		if w.IsBatchActive() {
			sawBatchActive = true
		}
	}}

	processed := w.RunDailyBatch(context.Background())
	if processed != 2 {
		t.Fatalf("expected 2 processed (text+visual), got %d", processed)
	}
	if !sawBatchActive {
		t.Fatal("expected IsBatchActive() == true during RunDailyBatch")
	}
	if w.IsBatchActive() {
		t.Fatal("expected IsBatchActive() == false after RunDailyBatch completes")
	}
	if gpu.lastPrio != gpuclient.PriorityCritical {
		t.Fatalf("expected PriorityCritical, got %s", gpu.lastPrio)
	}
}

type batchCheckGPU struct {
	gpuclient.Embedder
	check func()
}

func (g *batchCheckGPU) EmbedText(ctx context.Context, texts []string, p gpuclient.Priority) ([][]float32, error) {
	g.check()
	return g.Embedder.EmbedText(ctx, texts, p)
}
