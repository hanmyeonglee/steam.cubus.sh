package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidateSteamMediaURL(t *testing.T) {
	valid := []string{
		"https://shared.fastly.steamstatic.com/store_item_assets/steam/apps/123/header.jpg",
		"https://video.akamai.steamstatic.com/store_trailers/123/movie.mp4",
		"https://store.steampowered.com/public/images/foo.png",
		"https://steamcdn-a.akamaihd.net/steam/apps/123/ss.jpg",
		"https://steamstore-a.akamaihd.net/public/images/a.gif",
		"https://steamuserimages-a.akamaihd.net/ugc/1/2/",
	}
	for _, u := range valid {
		if _, err := ValidateSteamMediaURL(u); err != nil {
			t.Fatalf("expected valid URL %q, got error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"http://shared.fastly.steamstatic.com/a.jpg",
		"https://evil.akamaihd.net/a.jpg",
		"https://steamstatic.com/a.jpg",
		"https://evil-steamstatic.com/a.jpg",
		"https://127.0.0.1/a.jpg",
		"https://[::1]/a.jpg",
		"https://user:pass@shared.fastly.steamstatic.com/a.jpg",
		"https://shared.fastly.steamstatic.com:8443/a.jpg",
		"https://shared.fastly.steamstatic.com/a.jpg#frag",
		"https://shared.fastly.steamstatic.com/a\\b.jpg",
		"https://shared.fastly.steamstatic.com/a\nb.jpg",
		"file:///etc/passwd",
	}
	for _, u := range invalid {
		if _, err := ValidateSteamMediaURL(u); err == nil {
			t.Fatalf("expected SSRF rejection for %q", u)
		}
	}
}

func TestNormalizeSteamMediaURL(t *testing.T) {
	got := NormalizeSteamMediaURL("http://shared.fastly.steamstatic.com/a.jpg#section")
	if got != "https://shared.fastly.steamstatic.com/a.jpg" {
		t.Fatalf("unexpected normalized URL: %q", got)
	}
	if got := NormalizeSteamMediaURL("//cdn.akamai.steamstatic.com/b.png"); got != "https://cdn.akamai.steamstatic.com/b.png" {
		t.Fatalf("unexpected protocol-relative URL: %q", got)
	}
	if got := NormalizeSteamMediaURL("http://169.254.169.254/latest/meta-data"); got != "" {
		t.Fatalf("expected metadata URL rejected, got %q", got)
	}
	if got, err := ValidateSteamMediaURL("https://SHARED.FASTLY.STEAMSTATIC.COM:443/a.jpg"); err != nil || got != "https://shared.fastly.steamstatic.com/a.jpg" {
		t.Fatalf("expected normalized lowercase host without :443, got %q err=%v", got, err)
	}
}

func TestValidateIPBlocksPrivateAndReserved(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.5",
		"172.31.0.2",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"224.0.0.1",
		"240.0.0.1",
		"::1",
		"::",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:0:1.2.3.4",
		"fec0::1",
		"2001:10::1",
		"2001:20::1",
		"2001:db8::1",
	}
	for _, ipStr := range blocked {
		ip := netip.MustParseAddr(ipStr)
		if err := ValidateIP(ip); err == nil {
			t.Fatalf("expected IP %s to be blocked", ipStr)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "104.18.0.1", "2606:4700::1"}
	for _, ipStr := range allowed {
		ip := netip.MustParseAddr(ipStr)
		if err := ValidateIP(ip); err != nil {
			t.Fatalf("expected public IP %s allowed, got %v", ipStr, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetcherSSRFRedirectsAndSizeCap(t *testing.T) {
	ctx := context.Background()
	publicDNS := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("104.18.0.1")}, nil
	}
	privateDNS := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}

	// Private DNS resolution is blocked before hitting transport.
	fPriv := NewFetcher(5*time.Second, WithDNSResolver(privateDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatal("should not execute HTTP request when DNS resolves to loopback")
			return nil, nil
		}),
	}))
	if _, _, err := fPriv.FetchBytes(ctx, "https://shared.fastly.steamstatic.com/a.jpg", 1024); !errors.Is(err, ErrMediaSecurity) {
		t.Fatalf("expected ErrMediaSecurity, got %v", err)
	}

	// Redirect to disallowed host is blocked.
	fRedir := NewFetcher(5*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Location", "https://169.254.169.254/latest")
			rec.WriteHeader(http.StatusFound)
			return rec.Result(), nil
		}),
	}))
	if _, _, err := fRedir.FetchBytes(ctx, "https://shared.fastly.steamstatic.com/a.jpg", 1024); !errors.Is(err, ErrMediaSecurity) {
		t.Fatalf("expected redirect SSRF ErrMediaSecurity, got %v", err)
	}

	// Byte limit enforced on streaming body.
	fLarge := NewFetcher(5*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "image/jpeg")
			_, _ = rec.Write(bytes.Repeat([]byte("A"), 2048))
			return rec.Result(), nil
		}),
	}))
	if _, _, err := fLarge.FetchBytes(ctx, "https://shared.fastly.steamstatic.com/big.jpg", 1024); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("expected ErrMediaTooLarge, got %v", err)
	}

	// HLS fetcher validates variant & segment URLs.
	fHLS := NewFetcher(5*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.Path {
			case "/master.m3u8":
				_, _ = rec.WriteString("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8\n")
			case "/variant.m3u8":
				_, _ = rec.WriteString("#EXTM3U\nseg1.ts\nseg2.ts\n")
			case "/seg1.ts":
				_, _ = rec.WriteString("SEG1")
			case "/seg2.ts":
				_, _ = rec.WriteString("SEG2")
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}))
	hlsData, err := fHLS.FetchHLSSampleBytes(ctx, "https://video.fastly.steamstatic.com/master.m3u8", 2, 1024)
	if err != nil {
		t.Fatalf("FetchHLSSampleBytes failed: %v", err)
	}
	if string(hlsData) != "SEG1SEG2" {
		t.Fatalf("unexpected HLS bytes: %q", string(hlsData))
	}

	// Malicious HLS pointing to non-allowlisted host is rejected.
	fEvilHLS := NewFetcher(5*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString("#EXTM3U\nhttp://127.0.0.1:8080/internal\n")
			return rec.Result(), nil
		}),
	}))
	if _, err := fEvilHLS.FetchHLSSampleBytes(ctx, "https://video.fastly.steamstatic.com/evil.m3u8", 2, 1024); !errors.Is(err, ErrMediaSecurity) {
		t.Fatalf("expected ErrMediaSecurity for evil HLS segment, got %v", err)
	}
}

func TestPrepareVisualImageDownscaleAndValidation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1600, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1600; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatalf("png encode failed: %v", err)
	}

	prep, err := PrepareVisualImage(raw.Bytes(), 1024, 512*1024)
	if err != nil {
		t.Fatalf("PrepareVisualImage failed: %v", err)
	}
	if prep.Width != 1024 || prep.Height != 512 {
		t.Fatalf("expected 1024x512, got %dx%d", prep.Width, prep.Height)
	}
	if prep.OriginalFormat != "PNG" {
		t.Fatalf("expected PNG original format, got %q", prep.OriginalFormat)
	}
	if len(prep.JPEGBytes) == 0 || len(prep.JPEGBytes) > 512*1024 {
		t.Fatalf("unexpected jpeg size %d", len(prep.JPEGBytes))
	}

	if _, err := PrepareVisualImage([]byte("not an image"), 1024, 512*1024); err == nil {
		t.Fatal("expected error for invalid image bytes")
	}
}

func TestFFmpegExtractorsWhenInstalled(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed in test environment")
	}
	ctx := context.Background()

	// Generate a tiny 1-second synthetic mp4 with video + 440Hz audio using ffmpeg.
	tmpMP4, err := exec.CommandContext(ctx,
		"ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=160x120:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "mpeg4", "-c:a", "aac", "-f", "mp4", "-movflags", "frag_keyframe+empty_moov", "pipe:1",
	).Output()
	if err != nil {
		t.Skipf("synthetic mp4 generation skipped: %v", err)
	}

	frames, err := ExtractKeyframesFromBytes(ctx, tmpMP4, ".mp4", 2, 10*time.Second)
	if err != nil {
		t.Fatalf("ExtractKeyframesFromBytes failed: %v", err)
	}
	if len(frames) == 0 {
		t.Fatal("expected at least 1 extracted keyframe")
	}

	pcm, err := ExtractAudioWaveform(ctx, tmpMP4, ".mp4", 48_000, 5, 10*time.Second)
	if err != nil {
		t.Fatalf("ExtractAudioWaveform failed: %v", err)
	}
	if len(pcm) == 0 || len(pcm)%4 != 0 {
		t.Fatalf("unexpected PCM byte length: %d", len(pcm))
	}

	// Ensure suffix sanitization blocks path traversal or flag injection.
	if got := sanitizeSuffix("../evil.mp4"); got != ".bin" {
		t.Fatalf("expected .bin, got %q", got)
	}
	if _, err := url.Parse("https://shared.fastly.steamstatic.com/ok.jpg"); err != nil || !strings.HasPrefix(sanitizeSuffix(".mp4"), ".") {
		t.Fatal("unexpected helper failure")
	}
}

func TestValidateSteamMediaURLRejectsOverlongHost(t *testing.T) {
	overlong := "https://" + strings.Repeat("a", MaxRawHostLen+1) + ".steamstatic.com/a.jpg"
	if _, err := ValidateSteamMediaURL(overlong); !errors.Is(err, ErrMediaSecurity) {
		t.Fatalf("expected ErrMediaSecurity for overlong host, got %v", err)
	}
}

func TestFFmpegHardeningAndCancellation(t *testing.T) {
	t.Setenv("STEAM_TEST_SECRET", "SUPER_SECRET_VALUE")
	cmd := newFFmpegCmd(context.Background(), []string{"-i", "/tmp/in.mp4", "-an", "-sn", "-dn", "/tmp/out.jpg"})

	wantEnv := []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp"}
	if !slices.Equal(cmd.Env, wantEnv) {
		t.Fatalf("unexpected cmd.Env: got %v, want %v", cmd.Env, wantEnv)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatal("expected cmd.SysProcAttr.Setpgid == true")
	}
	if cmd.Cancel == nil {
		t.Fatal("expected custom cmd.Cancel for process-group SIGKILL")
	}
	if cmd.WaitDelay != 3*time.Second {
		t.Fatalf("expected cmd.WaitDelay == 3s, got %v", cmd.WaitDelay)
	}

	joined := strings.Join(cmd.Args, " ")
	for _, flag := range []string{
		"-threads 2",
		"-max_alloc 67108864",
		"-probesize 8M",
		"-analyzeduration 5M",
		"-protocol_whitelist file,pipe",
		"-format_whitelist " + FFmpegFormatWhitelist,
		"-codec_whitelist " + FFmpegCodecWhitelist,
	} {
		if !strings.Contains(joined, flag) {
			t.Fatalf("missing ffmpeg hardening flag %q in %q", flag, joined)
		}
	}

	// Canceled context must return ctx.Err() directly (never ErrMediaPermanent).
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runFFmpeg(cctx, []string{"-version"}, time.Second, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if IsPermanentMediaError(err) {
		t.Fatalf("canceled ffmpeg must not be classified as permanent media error: %v", err)
	}
	if os.Getenv("STEAM_TEST_SECRET") != "SUPER_SECRET_VALUE" {
		t.Fatal("unexpected mutation of parent env")
	}
}

type trackingReadCloser struct {
	r      io.Reader
	read   int64
	closed bool
}

func (tr *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := tr.r.Read(p)
	tr.read += int64(n)
	return n, err
}

func (tr *trackingReadCloser) Close() error {
	tr.closed = true
	return nil
}

func TestFetcherRedirectLoopEmptyHLSDrainAndCumulativeTimeout(t *testing.T) {
	publicDNS := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("104.18.0.1")}, nil
	}

	// 1. Redirect loop is marked ErrMediaPermanent.
	fLoop := NewFetcher(2*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.Path == "/a.jpg" {
				rec.Header().Set("Location", "https://shared.fastly.steamstatic.com/b.jpg")
			} else {
				rec.Header().Set("Location", "https://shared.fastly.steamstatic.com/a.jpg")
			}
			rec.WriteHeader(http.StatusFound)
			return rec.Result(), nil
		}),
	}))
	if _, _, err := fLoop.FetchBytes(context.Background(), "https://shared.fastly.steamstatic.com/a.jpg", 1024); !errors.Is(err, ErrMediaPermanent) {
		t.Fatalf("expected ErrMediaPermanent on redirect loop, got %v", err)
	}

	// 2. Empty HLS playlist is marked ErrMediaPermanent.
	fEmptyHLS := NewFetcher(2*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString("#EXTM3U\n#EXT-X-ENDLIST\n")
			return rec.Result(), nil
		}),
	}))
	if _, err := fEmptyHLS.FetchHLSSampleBytes(context.Background(), "https://video.fastly.steamstatic.com/empty.m3u8", 3, 1024); !errors.Is(err, ErrMediaPermanent) {
		t.Fatalf("expected ErrMediaPermanent on empty HLS playlist, got %v", err)
	}

	// 3. Non-200 error response body is drained up to 4 KiB before Close().
	body := &trackingReadCloser{r: bytes.NewReader(bytes.Repeat([]byte("X"), 32*1024))}
	fDrain := NewFetcher(2*time.Second, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       body,
			}, nil
		}),
	}))
	if _, _, err := fDrain.FetchBytes(context.Background(), "https://shared.fastly.steamstatic.com/503.jpg", 1024); err == nil {
		t.Fatal("expected error on 503 response")
	}
	if !body.closed {
		t.Fatal("expected response body closed")
	}
	if body.read != MaxErrorDrainBytes {
		t.Fatalf("expected exactly %d bytes drained on non-200 body, got %d", MaxErrorDrainBytes, body.read)
	}

	// 4. FetchHLSSampleBytes applies a single cumulative 2*timeout deadline.
	fSlowHLS := NewFetcher(60*time.Millisecond, WithDNSResolver(publicDNS), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/master.m3u8" {
				rec := httptest.NewRecorder()
				_, _ = rec.WriteString("#EXTM3U\nseg1.ts\nseg2.ts\n")
				return rec.Result(), nil
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(100 * time.Millisecond):
				rec := httptest.NewRecorder()
				_, _ = rec.WriteString("DATA")
				return rec.Result(), nil
			}
		}),
	}))
	if _, err := fSlowHLS.FetchHLSSampleBytes(context.Background(), "https://video.fastly.steamstatic.com/master.m3u8", 2, 1024); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cumulative HLS timeout DeadlineExceeded, got %v", err)
	}
}
