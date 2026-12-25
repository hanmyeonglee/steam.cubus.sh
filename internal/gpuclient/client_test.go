package gpuclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func makeVec(dim int, val float32) []float32 {
	v := make([]float32, dim)
	for i := range v {
		v[i] = val
	}
	return v
}

func TestClientDisabledDegradesGracefully(t *testing.T) {
	c, err := NewClient("", 5*time.Second)
	if err != nil {
		t.Fatalf("NewClient empty URL failed: %v", err)
	}
	if c.Available() {
		t.Fatal("expected Available() == false when GPU_WORKER_URL unset")
	}
	if _, err := c.EmbedText(context.Background(), []string{"hello"}, PriorityHigh); !errors.Is(err, ErrGPUWorkerUnavailable) {
		t.Fatalf("expected ErrGPUWorkerUnavailable, got %v", err)
	}
	if _, err := c.EmbedImageText(context.Background(), []string{"pixel art"}, PriorityHigh); !errors.Is(err, ErrGPUWorkerUnavailable) {
		t.Fatalf("expected ErrGPUWorkerUnavailable, got %v", err)
	}
	if _, err := c.EmbedAudioText(context.Background(), []string{"piano"}, PriorityHigh); !errors.Is(err, ErrGPUWorkerUnavailable) {
		t.Fatalf("expected ErrGPUWorkerUnavailable, got %v", err)
	}
}

func TestClientEndpointsAndBackoff(t *testing.T) {
	ctx := context.Background()
	var textCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/embed/text":
			if textCalls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":"queue_full"}}`))
				return
			}
			if body["model"] != "bge-m3" || body["priority"] != "high" {
				t.Errorf("unexpected text request body: %v", body)
			}
			texts := body["texts"].([]any)
			vecs := make([][]float32, len(texts))
			for i := range vecs {
				vecs[i] = makeVec(TextEmbeddingDim, 0.25)
			}
			_ = json.NewEncoder(w).Encode(embedResponse{Model: "bge-m3", Dim: TextEmbeddingDim, Vectors: vecs})
		case "/v1/embed/image":
			if body["model"] != "siglip2" {
				t.Errorf("unexpected image model: %v", body["model"])
			}
			var count int
			if imgs, ok := body["images_b64"].([]any); ok {
				count = len(imgs)
				if _, hasTexts := body["texts"]; hasTexts {
					t.Error("texts must be omitted when images_b64 is sent")
				}
			} else if texts, ok := body["texts"].([]any); ok {
				count = len(texts)
				if _, hasImgs := body["images_b64"]; hasImgs {
					t.Error("images_b64 must be omitted when texts is sent")
				}
			}
			vecs := make([][]float32, count)
			for i := range vecs {
				vecs[i] = makeVec(VisualEmbeddingDim, 0.5)
			}
			_ = json.NewEncoder(w).Encode(embedResponse{Model: "siglip2", Dim: VisualEmbeddingDim, Vectors: vecs})
		case "/v1/embed/audio":
			if body["model"] != "clap" || int(body["sample_rate"].(float64)) != 48000 {
				t.Errorf("unexpected audio body: %v", body)
			}
			var count int
			if wfs, ok := body["waveforms_f32_b64"].([]any); ok {
				count = len(wfs)
			} else if texts, ok := body["texts"].([]any); ok {
				count = len(texts)
			}
			vecs := make([][]float32, count)
			for i := range vecs {
				vecs[i] = makeVec(AudioEmbeddingDim, 0.75)
			}
			_ = json.NewEncoder(w).Encode(embedResponse{Model: "clap", Dim: AudioEmbeddingDim, Vectors: vecs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var sleeps []time.Duration
	c, err := NewClient(srv.URL, 5*time.Second,
		WithHTTPClient(srv.Client()),
		WithRetryConfig(3, func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}, func() time.Duration { return 0 }),
	)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	c.highPriorityCooldown = 0 // disable cooldown in this endpoint smoke test

	tVecs, err := c.EmbedText(ctx, []string{"cozy pixel roguelike"}, PriorityHigh)
	if err != nil || len(tVecs) != 1 || len(tVecs[0]) != TextEmbeddingDim {
		t.Fatalf("EmbedText failed: err=%v len=%d", err, len(tVecs))
	}
	if len(sleeps) != 1 || sleeps[0] != time.Second {
		t.Fatalf("expected 1s Retry-After backoff, got %v", sleeps)
	}

	itVecs, err := c.EmbedImageText(ctx, []string{"neon rain"}, PriorityHigh)
	if err != nil || len(itVecs) != 1 || len(itVecs[0]) != VisualEmbeddingDim {
		t.Fatalf("EmbedImageText failed: err=%v", err)
	}

	imVecs, err := c.EmbedImages(ctx, [][]byte{[]byte("fakejpg1"), []byte("fakejpg2")}, PriorityLow)
	if err != nil || len(imVecs) != 2 {
		t.Fatalf("EmbedImages failed: err=%v len=%d", err, len(imVecs))
	}

	atVecs, err := c.EmbedAudioText(ctx, []string{"melancholic piano"}, PriorityHigh)
	if err != nil || len(atVecs) != 1 || len(atVecs[0]) != AudioEmbeddingDim {
		t.Fatalf("EmbedAudioText failed: err=%v", err)
	}

	auVecs, err := c.EmbedAudio(ctx, [][]byte{[]byte{0, 0, 0, 0, 0, 0, 0x80, 0x3f}}, 48000, PriorityLow)
	if err != nil || len(auVecs) != 1 {
		t.Fatalf("EmbedAudio failed: err=%v", err)
	}
}

func TestClientTextBodyBudgetAudioCapAndRetryAfterOverflow(t *testing.T) {
	// Retry-After overflow guard.
	if got := parseRetryAfter("1e12"); got != maxRetryDelay {
		t.Fatalf("expected huge Retry-After clamped to %v, got %v", maxRetryDelay, got)
	}

	// EmbedText chunks batches to stay under gpu-worker's 2 MiB MAX_TEXT_BODY_BYTES.
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.ContentLength > MaxTextBodyBytes {
			t.Errorf("request body %d exceeded MaxTextBodyBytes %d", r.ContentLength, MaxTextBodyBytes)
		}
		var body embedTextRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		vecs := make([][]float32, len(body.Texts))
		for i := range vecs {
			vecs[i] = makeVec(TextEmbeddingDim, 0.1)
		}
		_ = json.NewEncoder(w).Encode(embedResponse{Model: "bge-m3", Dim: TextEmbeddingDim, Vectors: vecs})
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, 5*time.Second, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	// 64 texts x 32,768 ASCII chars = ~2.1 MiB -> must split into >= 2 requests under 2 MiB each.
	bigText := strings.Repeat("a", MaxTextChars)
	texts := make([]string, 64)
	for i := range texts {
		texts[i] = bigText
	}
	vecs, err := c.EmbedText(context.Background(), texts, PriorityLow)
	if err != nil || len(vecs) != 64 {
		t.Fatalf("EmbedText chunking failed: len=%d err=%v", len(vecs), err)
	}
	if posts.Load() < 2 {
		t.Fatalf("expected >= 2 chunked POSTs to stay under 2 MiB, got %d", posts.Load())
	}

	// EmbedAudio rejects waveforms exceeding 60s @ 48kHz.
	oversizedPCM := make([]byte, MaxAudioBytes+4)
	if _, err := c.EmbedAudio(context.Background(), [][]byte{oversizedPCM}, CLAPSampleRate, PriorityLow); err == nil {
		t.Fatal("expected error for >60s audio waveform")
	}
}

func TestHighPriorityCapAndFastBackoff(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("busy"))
	}))
	defer srv.Close()

	var sleeps []time.Duration
	c, err := NewClient(srv.URL, 5*time.Second,
		WithHTTPClient(srv.Client()),
		WithRetryConfig(4, func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}, func() time.Duration { return 0 }),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.EmbedText(context.Background(), []string{"cozy"}, PriorityHigh)
	if !errors.Is(err, ErrGPUWorkerUnavailable) {
		t.Fatalf("expected ErrGPUWorkerUnavailable, got %v", err)
	}
	if attempts.Load() != highPriorityMaxAttempts {
		t.Fatalf("expected PriorityHigh capped to %d attempts, got %d", highPriorityMaxAttempts, attempts.Load())
	}
	if len(sleeps) != 1 || sleeps[0] != highPriorityBackoff {
		t.Fatalf("expected single 250ms backoff for PriorityHigh, got %v", sleeps)
	}
}

func TestPriorityLowWaitsForHighPriorityAndCooldown(t *testing.T) {
	highEntered := make(chan struct{})
	releaseHigh := make(chan struct{})
	var lowStartedDuringHigh atomic.Bool
	var highDone atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body embedTextRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Priority == PriorityHigh {
			close(highEntered)
			<-releaseHigh
			highDone.Store(true)
		} else if !highDone.Load() {
			lowStartedDuringHigh.Store(true)
		}
		vecs := make([][]float32, len(body.Texts))
		for i := range vecs {
			vecs[i] = makeVec(TextEmbeddingDim, 0.2)
		}
		_ = json.NewEncoder(w).Encode(embedResponse{Model: "bge-m3", Dim: TextEmbeddingDim, Vectors: vecs})
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, 5*time.Second, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	// Use a short cooldown so test runs fast while exercising both activeHigh and cooldown paths.
	c.highPriorityCooldown = 80 * time.Millisecond

	highErrCh := make(chan error, 1)
	go func() {
		_, err := c.EmbedText(context.Background(), []string{"live query"}, PriorityHigh)
		highErrCh <- err
	}()
	select {
	case <-highEntered:
	case err := <-highErrCh:
		t.Fatalf("high-priority EmbedText failed before reaching server: %v", err)
	}

	// Low-priority call with short ctx cancels cleanly while PriorityHigh is active.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := c.EmbedText(shortCtx, []string{"bg cancel"}, PriorityLow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected low-priority call to respect ctx cancellation while waiting, got %v", err)
	}

	lowDoneCh := make(chan time.Time, 1)
	go func() {
		_, err := c.EmbedText(context.Background(), []string{"bg doc"}, PriorityLow)
		if err != nil {
			t.Errorf("low-priority EmbedText failed: %v", err)
		}
		lowDoneCh <- time.Now()
	}()

	time.Sleep(25 * time.Millisecond)
	releasedAt := time.Now()
	close(releaseHigh)

	if err := <-highErrCh; err != nil {
		t.Fatalf("high-priority EmbedText failed: %v", err)
	}
	lowCompletedAt := <-lowDoneCh
	if lowStartedDuringHigh.Load() {
		t.Fatal("PriorityLow request executed while PriorityHigh was active")
	}
	if lowCompletedAt.Sub(releasedAt) < 60*time.Millisecond {
		t.Fatalf("PriorityLow did not wait for high-priority cooldown (delta=%v)", lowCompletedAt.Sub(releasedAt))
	}
}

type countReadCloser struct {
	r    io.Reader
	read int64
}

func (c *countReadCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}
func (c *countReadCloser) Close() error { return nil }

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestErrorResponseReadBoundedTo16KiBAndTruncateRunes(t *testing.T) {
	body := &countReadCloser{r: bytes.NewReader(bytes.Repeat([]byte("E"), 256*1024))}
	c, err := NewClient("http://gpu-worker:8000", 5*time.Second,
		WithHTTPClient(&http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			}),
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.EmbedText(context.Background(), []string{"hi"}, PriorityHigh); err == nil {
		t.Fatal("expected error on 400 response")
	}
	if body.read != maxErrorResponseBytes {
		t.Fatalf("expected non-200 read bounded to %d bytes, got %d", maxErrorResponseBytes, body.read)
	}

	// truncateRunes fast-path and multi-byte safety.
	if got := truncateRunes("short", 10); got != "short" {
		t.Fatalf("unexpected fast-path truncate: %q", got)
	}
	ko := "할로우나이트실크송"
	got := truncateRunes(ko, 4)
	if got != "할로우나" || !utf8.ValidString(got) {
		t.Fatalf("unexpected UTF-8 rune truncation: %q", got)
	}
}
