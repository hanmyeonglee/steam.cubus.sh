package embedder

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/models"
)

type fakeGPU struct {
	available   bool
	lastPrio    gpuclient.Priority
	textCalls   int
	imageCalls  int
	audioCalls  int
}

func (f *fakeGPU) Available() bool { return f.available }
func (f *fakeGPU) ModelIDs() (string, string, string) { return "bge-m3", "siglip2", "clap" }
func (f *fakeGPU) EmbedText(_ context.Context, texts []string, p gpuclient.Priority) ([][]float32, error) {
	f.lastPrio = p
	f.textCalls++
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
	rt          models.RuntimeSettings
	textPending []TextTitleRow
	visPending  []VisualTitleRow
	audPending  []AudioTitleRow
	savedText   []TextVectorRecord
	savedVis    []VisualVectorRecord
	savedAud    []AudioVectorRecord
}

func (s *fakeEmbedStore) GetRuntimeSettings(context.Context) (models.RuntimeSettings, error) {
	return s.rt, nil
}
func (s *fakeEmbedStore) ListPendingTextTitles(context.Context, int) ([]TextTitleRow, error) {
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
func (s *fakeEmbedStore) SaveVisualEmbeddings(_ context.Context, _ []int64, _ []int64, recs []VisualVectorRecord) error {
	s.savedVis = append(s.savedVis, recs...)
	return nil
}
func (s *fakeEmbedStore) ListPendingAudioTitles(context.Context, int) ([]AudioTitleRow, error) {
	out := s.audPending
	s.audPending = nil
	return out, nil
}
func (s *fakeEmbedStore) SaveAudioEmbeddings(_ context.Context, _ []int64, recs []AudioVectorRecord) error {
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

	// 2. Runs Text -> Visual -> Audio with PriorityLow.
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
		if gpu.lastPrio != gpuclient.PriorityLow {
			t.Fatalf("expected PriorityLow for background embedder, got %s", gpu.lastPrio)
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

	// Repeated transient errors cap after maxTransientMediaAttempts so queue is never permanently wedged.
	transientStore := &fakeEmbedStore{
		rt: models.RuntimeSettings{EmbedderEnabled: true},
	}
	wT := NewWorker(transientStore, &fakeGPU{available: true}, failingMedia{err: errors.New("temporary 503")}, cfg)
	for attempt := 1; attempt <= maxTransientMediaAttempts; attempt++ {
		transientStore.visPending = []VisualTitleRow{{
			AppID:       99,
			Screenshots: []string{"https://shared.fastly.steamstatic.com/flaky.jpg"},
		}}
		n, err := wT.RunOnce(ctx)
		if err != nil {
			t.Fatalf("attempt %d unexpected err: %v", attempt, err)
		}
		if attempt < maxTransientMediaAttempts && n != 0 {
			t.Fatalf("attempt %d should defer, got n=%d", attempt, n)
		}
		if attempt == maxTransientMediaAttempts && n != 1 {
			t.Fatalf("attempt %d should mark complete to prevent starvation, got n=%d", attempt, n)
		}
	}
}
