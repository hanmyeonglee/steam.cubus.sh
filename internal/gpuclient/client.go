package gpuclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	MaxTextBatch       = 64
	MaxTextChars       = 32_768
	MaxTextBodyBytes   = 2 << 20 // 2 MiB
	MaxImageBatch      = 32
	MaxImageTextBatch  = 64
	MaxImageTextChars  = 4_096
	MaxImageBodyBytes  = 16 << 20 // 16 MiB
	MaxAudioBatch      = 16
	MaxAudioTextBatch  = 64
	MaxAudioTextChars  = 4_096
	MaxAudioBodyBytes  = 32 << 20 // 32 MiB
	CLAPSampleRate     = 48_000
	MaxAudioDurationS  = 60
	MaxAudioBytes      = CLAPSampleRate * MaxAudioDurationS * 4
	TextEmbeddingDim   = 1024
	VisualEmbeddingDim = 768
	AudioEmbeddingDim  = 512

	maxResponseBytes         = 16 << 20 // 16 MiB
	maxErrorResponseBytes    = 16 << 10 // 16 KiB
	maxRetryDelay            = 10 * time.Second
	defaultAttempts          = 4
	highPriorityMaxAttempts  = 2
	highPriorityBackoff      = 250 * time.Millisecond
	highPriorityCooldown     = 2 * time.Second
	highPriorityPollInterval = 50 * time.Millisecond
)

// Priority maps to gpu-worker's PriorityLevel ("critical" | "high" | "normal" | "low").
type Priority string

const (
	PriorityCritical Priority = "critical"
	PriorityHigh     Priority = "high"
	PriorityNormal   Priority = "normal"
	PriorityLow      Priority = "low"
)

// ErrGPUWorkerUnavailable signals that GPU_WORKER_URL is unset or unreachable.
var ErrGPUWorkerUnavailable = errors.New("gpu_worker_unavailable")

// Embedder defines the 3-channel inference boundary delegated to infra/gpu-worker.
type Embedder interface {
	Available() bool
	EmbedText(ctx context.Context, texts []string, priority Priority) ([][]float32, error)
	EmbedImageText(ctx context.Context, texts []string, priority Priority) ([][]float32, error)
	EmbedImages(ctx context.Context, images [][]byte, priority Priority) ([][]float32, error)
	EmbedAudioText(ctx context.Context, texts []string, priority Priority) ([][]float32, error)
	EmbedAudio(ctx context.Context, waveforms [][]byte, sampleRate int, priority Priority) ([][]float32, error)
	ModelIDs() (text, visual, audio string)
}

type embedTextRequest struct {
	Texts    []string `json:"texts"`
	Model    string   `json:"model"`
	Priority Priority `json:"priority"`
}

type embedImageRequest struct {
	Texts     []string `json:"texts,omitempty"`
	ImagesB64 []string `json:"images_b64,omitempty"`
	Model     string   `json:"model"`
	Priority  Priority `json:"priority"`
}

type embedAudioRequest struct {
	Texts           []string `json:"texts,omitempty"`
	WaveformsF32B64 []string `json:"waveforms_f32_b64,omitempty"`
	SampleRate      int      `json:"sample_rate"`
	Model           string   `json:"model"`
	Priority        Priority `json:"priority"`
}

type embedResponse struct {
	Model   string      `json:"model"`
	Dim     int         `json:"dim"`
	Vectors [][]float32 `json:"vectors"`
}

// Client implements Embedder over HTTP against cubus.sh's centralized gpu-worker.
type Client struct {
	baseURL              string
	textModel            string
	visualModel          string
	audioModel           string
	httpClient           *http.Client
	maxAttempts          int
	sleepFn              func(context.Context, time.Duration) error
	jitterFn             func() time.Duration
	activeHigh           atomic.Int32
	lastHighUnixNano     atomic.Int64
	highPriorityCooldown time.Duration
	nowFn                func() time.Time
	gateSleepFn          func(context.Context, time.Duration) error
}

// Option customizes a Client (used in unit tests).
type Option func(*Client)

func WithHTTPClient(c *http.Client) Option {
	return func(cl *Client) { cl.httpClient = c }
}

func WithModels(text, visual, audio string) Option {
	return func(cl *Client) {
		if text != "" {
			cl.textModel = text
		}
		if visual != "" {
			cl.visualModel = visual
		}
		if audio != "" {
			cl.audioModel = audio
		}
	}
}

func WithRetryConfig(maxAttempts int, sleepFn func(context.Context, time.Duration) error, jitterFn func() time.Duration) Option {
	return func(cl *Client) {
		if maxAttempts > 0 {
			cl.maxAttempts = maxAttempts
		}
		if sleepFn != nil {
			cl.sleepFn = sleepFn
		}
		if jitterFn != nil {
			cl.jitterFn = jitterFn
		}
	}
}

// NewClient creates a gpu-worker HTTP client. If baseURL is empty, Available() returns false
// and all Embed* methods return ErrGPUWorkerUnavailable cleanly.
func NewClient(baseURL string, timeout time.Duration, opts ...Option) (*Client, error) {
	cleaned := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleaned != "" {
		u, err := url.Parse(cleaned)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, errors.New("GPU_WORKER_URL must be a clean http:// or https:// URL without credentials or fragments")
		}
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	c := &Client{
		baseURL:              cleaned,
		textModel:            "bge-m3",
		visualModel:          "siglip2",
		audioModel:           "clap",
		maxAttempts:          defaultAttempts,
		sleepFn:              sleepContext,
		highPriorityCooldown: highPriorityCooldown,
		nowFn:                time.Now,
		gateSleepFn:          sleepContext,
		jitterFn: func() time.Duration {
			return time.Duration(rand.Float64() * float64(250*time.Millisecond))
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil // Never route internal gpu network calls through HTTP_PROXY.
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 64
		tr.MaxConnsPerHost = 96
		tr.IdleConnTimeout = 60 * time.Second
		c.httpClient = &http.Client{
			Timeout:   timeout,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return c, nil
}

func (c *Client) Available() bool {
	return c != nil && c.baseURL != ""
}

// Ping checks gpu-worker /healthz with a short 2-second timeout.
func (c *Client) Ping(ctx context.Context) bool {
	if !c.Available() {
		return false
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pingCtx, http.MethodGet, c.baseURL+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (c *Client) ModelIDs() (string, string, string) {
	if c == nil {
		return "bge-m3", "siglip2", "clap"
	}
	return c.textModel, c.visualModel, c.audioModel
}

func (c *Client) EmbedText(ctx context.Context, texts []string, priority Priority) ([][]float32, error) {
	if !c.Available() {
		return nil, ErrGPUWorkerUnavailable
	}
	if len(texts) == 0 {
		return nil, errors.New("texts must not be empty")
	}

	out := make([][]float32, 0, len(texts))
	// Chunk respecting both MaxTextBatch (64) and gpu-worker's 2 MiB MAX_TEXT_BODY_BYTES cap.
	const bodyBudget = MaxTextBodyBytes - (128 << 10)
	var batch []string
	var batchBytes int

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		prio := normalizePriority(priority)
		vecs, err := c.postEmbed(ctx, "/v1/embed/text", embedTextRequest{
			Texts:    batch,
			Model:    c.textModel,
			Priority: prio,
		}, prio, len(batch), TextEmbeddingDim)
		if err != nil {
			return err
		}
		out = append(out, vecs...)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}

	for _, raw := range texts {
		t := truncateRunes(raw, MaxTextChars)
		encodedLen := len(t) + 8
		if b, err := json.Marshal(t); err == nil {
			encodedLen = len(b) + 2
		}
		if len(batch) >= MaxTextBatch || (len(batch) > 0 && batchBytes+encodedLen > bodyBudget) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		batch = append(batch, t)
		batchBytes += encodedLen
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) EmbedImageText(ctx context.Context, texts []string, priority Priority) ([][]float32, error) {
	if !c.Available() {
		return nil, ErrGPUWorkerUnavailable
	}
	if len(texts) == 0 {
		return nil, errors.New("texts must not be empty")
	}

	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += MaxImageTextBatch {
		end := min(start+MaxImageTextBatch, len(texts))
		chunk := make([]string, end-start)
		for i, t := range texts[start:end] {
			chunk[i] = truncateRunes(t, MaxImageTextChars)
		}
		prio := normalizePriority(priority)
		vecs, err := c.postEmbed(ctx, "/v1/embed/image", embedImageRequest{
			Texts:    chunk,
			Model:    c.visualModel,
			Priority: prio,
		}, prio, len(chunk), VisualEmbeddingDim)
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

func (c *Client) EmbedImages(ctx context.Context, images [][]byte, priority Priority) ([][]float32, error) {
	if !c.Available() {
		return nil, ErrGPUWorkerUnavailable
	}
	if len(images) == 0 {
		return nil, errors.New("images must not be empty")
	}

	out := make([][]float32, 0, len(images))
	// Chunk respecting both MaxImageBatch (32) and MaxImageBodyBytes (16 MiB including JSON overhead).
	const bodyBudget = MaxImageBodyBytes - (256 << 10)
	var batch []string
	var batchBytes int

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		prio := normalizePriority(priority)
		vecs, err := c.postEmbed(ctx, "/v1/embed/image", embedImageRequest{
			ImagesB64: batch,
			Model:     c.visualModel,
			Priority:  prio,
		}, prio, len(batch), VisualEmbeddingDim)
		if err != nil {
			return err
		}
		out = append(out, vecs...)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}

	for i, img := range images {
		if len(img) == 0 {
			return nil, fmt.Errorf("images[%d] must not be empty", i)
		}
		b64 := base64.StdEncoding.EncodeToString(img)
		if len(b64)+16 > bodyBudget {
			return nil, fmt.Errorf("images[%d] exceeds gpu-worker 16 MiB body cap", i)
		}
		if len(batch) >= MaxImageBatch || (len(batch) > 0 && batchBytes+len(b64)+4 > bodyBudget) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		batch = append(batch, b64)
		batchBytes += len(b64) + 4
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) EmbedAudioText(ctx context.Context, texts []string, priority Priority) ([][]float32, error) {
	if !c.Available() {
		return nil, ErrGPUWorkerUnavailable
	}
	if len(texts) == 0 {
		return nil, errors.New("texts must not be empty")
	}

	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += MaxAudioTextBatch {
		end := min(start+MaxAudioTextBatch, len(texts))
		chunk := make([]string, end-start)
		for i, t := range texts[start:end] {
			chunk[i] = truncateRunes(t, MaxAudioTextChars)
		}
		prio := normalizePriority(priority)
		vecs, err := c.postEmbed(ctx, "/v1/embed/audio", embedAudioRequest{
			Texts:      chunk,
			SampleRate: CLAPSampleRate,
			Model:      c.audioModel,
			Priority:   prio,
		}, prio, len(chunk), AudioEmbeddingDim)
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

func (c *Client) EmbedAudio(ctx context.Context, waveforms [][]byte, sampleRate int, priority Priority) ([][]float32, error) {
	if !c.Available() {
		return nil, ErrGPUWorkerUnavailable
	}
	if len(waveforms) == 0 {
		return nil, errors.New("waveforms must not be empty")
	}
	if sampleRate == 0 {
		sampleRate = CLAPSampleRate
	}
	if sampleRate != CLAPSampleRate {
		return nil, fmt.Errorf("unsupported audio sample_rate %d (gpu-worker requires %d)", sampleRate, CLAPSampleRate)
	}

	out := make([][]float32, 0, len(waveforms))
	const bodyBudget = MaxAudioBodyBytes - (256 << 10)
	var batch []string
	var batchBytes int

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		prio := normalizePriority(priority)
		vecs, err := c.postEmbed(ctx, "/v1/embed/audio", embedAudioRequest{
			WaveformsF32B64: batch,
			SampleRate:      sampleRate,
			Model:           c.audioModel,
			Priority:        prio,
		}, prio, len(batch), AudioEmbeddingDim)
		if err != nil {
			return err
		}
		out = append(out, vecs...)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}

	for i, wf := range waveforms {
		if len(wf) == 0 || len(wf)%4 != 0 {
			return nil, fmt.Errorf("waveforms[%d] must be non-empty float32 PCM", i)
		}
		if len(wf) > MaxAudioBytes {
			return nil, fmt.Errorf("waveforms[%d] exceeds %ds limit (%d bytes at %d Hz)", i, MaxAudioDurationS, MaxAudioBytes, CLAPSampleRate)
		}
		b64 := base64.StdEncoding.EncodeToString(wf)
		if len(b64)+16 > bodyBudget {
			return nil, fmt.Errorf("waveforms[%d] exceeds gpu-worker 32 MiB body cap", i)
		}
		if len(batch) >= MaxAudioBatch || (len(batch) > 0 && batchBytes+len(b64)+4 > bodyBudget) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		batch = append(batch, b64)
		batchBytes += len(b64) + 4
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

// waitForHighPriorityClear yields background low-priority calls while live MCP calls are active or cooling down.
func (c *Client) waitForHighPriorityClear(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.activeHigh.Load() > 0 {
			if err := c.gateSleepFn(ctx, highPriorityPollInterval); err != nil {
				return err
			}
			continue
		}
		lastNano := c.lastHighUnixNano.Load()
		if lastNano > 0 && c.highPriorityCooldown > 0 {
			elapsed := c.nowFn().Sub(time.Unix(0, lastNano))
			if elapsed < c.highPriorityCooldown {
				wait := c.highPriorityCooldown - elapsed
				if wait > highPriorityPollInterval {
					wait = highPriorityPollInterval
				}
				if err := c.gateSleepFn(ctx, wait); err != nil {
					return err
				}
				continue
			}
		}
		return nil
	}
}

func (c *Client) postEmbed(ctx context.Context, path string, payload any, priority Priority, expectedCount, expectedDim int) ([][]float32, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal gpu-worker request: %w", err)
	}

	if priority == PriorityHigh {
		c.activeHigh.Add(1)
		defer func() {
			c.lastHighUnixNano.Store(c.nowFn().UnixNano())
			c.activeHigh.Add(-1)
		}()
	}

	attempts := c.maxAttempts
	if priority == PriorityHigh && attempts > highPriorityMaxAttempts {
		attempts = highPriorityMaxAttempts
	}

	endpoint := c.baseURL + path
	var lastErr error

	for attempt := range attempts {
		if priority == PriorityLow {
			if err := c.waitForHighPriorityClear(ctx); err != nil {
				return nil, err
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		var delay time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("%w: %v", ErrGPUWorkerUnavailable, err)
			if priority == PriorityHigh {
				delay = highPriorityBackoff
			} else {
				delay = min(time.Duration(500<<attempt)*time.Millisecond, maxRetryDelay)
			}
		} else {
			status := resp.StatusCode
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

			if status == http.StatusOK {
				raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
				resp.Body.Close()
				if readErr != nil {
					return nil, fmt.Errorf("read gpu-worker response: %w", readErr)
				}
				if len(raw) > maxResponseBytes {
					return nil, errors.New("gpu-worker response exceeded max size")
				}
				var decoded embedResponse
				if err := json.Unmarshal(raw, &decoded); err != nil {
					return nil, fmt.Errorf("decode gpu-worker response: %w", err)
				}
				if err := validateVectors(decoded, expectedCount, expectedDim); err != nil {
					return nil, err
				}
				return decoded.Vectors, nil
			}

			// Bound non-200 error body reads to 16 KiB to avoid large allocations.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorResponseBytes))
			resp.Body.Close()

			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
				lastErr = fmt.Errorf("%w (HTTP %d on %s)", ErrGPUWorkerUnavailable, status, path)
				if retryAfter > 0 {
					if priority == PriorityHigh {
						delay = min(retryAfter, time.Second)
					} else {
						delay = retryAfter
					}
				} else if priority == PriorityHigh {
					delay = highPriorityBackoff
				} else {
					delay = min(time.Duration(500<<attempt)*time.Millisecond, maxRetryDelay)
				}
			} else {
				return nil, fmt.Errorf("gpu-worker rejected %s with HTTP %d", path, status)
			}
		}

		if attempt == attempts-1 {
			break
		}
		jitter := c.jitterFn()
		if priority == PriorityHigh && jitter > 50*time.Millisecond {
			jitter = 50 * time.Millisecond
		}
		if err := c.sleepFn(ctx, delay+jitter); err != nil {
			return nil, err
		}
	}

	return nil, lastErr
}

func validateVectors(resp embedResponse, expectedCount, expectedDim int) error {
	if resp.Dim != expectedDim {
		return fmt.Errorf("gpu-worker returned dim=%d, expected %d", resp.Dim, expectedDim)
	}
	if len(resp.Vectors) != expectedCount {
		return fmt.Errorf("gpu-worker returned %d vectors, expected %d", len(resp.Vectors), expectedCount)
	}
	for i, vec := range resp.Vectors {
		if len(vec) != expectedDim {
			return fmt.Errorf("gpu-worker vector[%d] has dim=%d, expected %d", i, len(vec), expectedDim)
		}
		for j, v := range vec {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return fmt.Errorf("gpu-worker vector[%d][%d] is non-finite", i, j)
			}
		}
	}
	return nil
}

func normalizePriority(p Priority) Priority {
	switch p {
	case PriorityCritical, PriorityHigh, PriorityNormal, PriorityLow:
		return p
	default:
		return PriorityNormal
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

func parseRetryAfter(raw string) time.Duration {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(cleaned, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs > 0 {
		if secs >= maxRetryDelay.Seconds() {
			return maxRetryDelay
		}
		return time.Duration(secs * float64(time.Second))
	}
	if ts, err := http.ParseTime(cleaned); err == nil {
		if d := time.Until(ts); d > 0 {
			return min(d, maxRetryDelay)
		}
	}
	return 0
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
