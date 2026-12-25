package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/idna"
)

const (
	DefaultMaxMediaBytes       int64 = 25 * 1024 * 1024
	DefaultMediaTimeout              = 15 * time.Second
	MaxRedirectHops                  = 3
	FFmpegTimeout                    = 25 * time.Second
	MaxVisualDecodePixels            = 25_000_000 // 25 MP pixel-bomb guard
	MaxVisualEdgePx                  = 1024
	MaxEncodedVisualBytes            = 512 * 1024
	FFmpegFormatWhitelist            = "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,gif,mpegts,aac,mp3,ogg,wav,flac"
	FFmpegCodecWhitelist             = "h264,vp8,vp9,av1,gif,mjpeg,png,webp,aac,mp3,opus,vorbis,flac,pcm_s16le,pcm_f32le,hevc,mpeg4,theora"
	MaxRawHostLen                    = 1024
	MaxErrorDrainBytes         int64 = 4096
	MaxFFmpegPCMBytes          int64 = 48_000 * 60 * 4 // 60s @ 48kHz f32le mono (~11.5 MiB)
	MaxFFmpegStderrBytes       int64 = 4096
)

var (
	ErrMediaSecurity  = errors.New("steam media security violation")
	ErrMediaNotFound  = errors.New("steam media not found")
	ErrMediaTooLarge  = errors.New("steam media exceeds size limit")
	ErrMediaPermanent = errors.New("steam media permanent error")

	allowedSuffixes = []string{
		".steamstatic.com",
		".steampowered.com",
	}
	exactAllowedHosts = map[string]struct{}{
		"steamcdn-a.akamaihd.net":        {},
		"steamstore-a.akamaihd.net":      {},
		"steamuserimages-a.akamaihd.net": {},
	}
	dnsLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

	blockedPrefixes = mustParsePrefixes(
		"0.0.0.0/8",          // RFC 1122 "this network"
		"10.0.0.0/8",         // RFC 1918 private
		"100.64.0.0/10",      // RFC 6598 CGNAT
		"127.0.0.0/8",        // loopback
		"169.254.0.0/16",     // link-local
		"172.16.0.0/12",      // RFC 1918 private
		"192.0.0.0/24",       // IETF protocol assignments
		"192.0.2.0/24",       // TEST-NET-1
		"192.88.99.0/24",     // 6to4 relay anycast
		"192.168.0.0/16",     // RFC 1918 private
		"198.18.0.0/15",      // benchmarking
		"198.51.100.0/24",    // TEST-NET-2
		"203.0.113.0/24",     // TEST-NET-3
		"224.0.0.0/4",        // multicast
		"240.0.0.0/4",        // reserved / broadcast
		"::/128",             // unspecified
		"::1/128",            // loopback
		"::ffff:0:0:0/96",    // IPv4-translated (RFC 2765)
		"64:ff9b::/96",       // NAT64 well-known
		"64:ff9b:1::/48",     // NAT64 local-use
		"100::/64",           // discard-only
		"2001::/32",          // Teredo
		"2001:2::/48",        // benchmarking
		"2001:10::/28",       // ORCHID (RFC 4843)
		"2001:20::/28",       // ORCHIDv2 (RFC 7343)
		"2001:db8::/32",      // documentation
		"2002::/16",          // 6to4
		"fc00::/7",           // ULA
		"fe80::/10",          // link-local
		"fec0::/10",          // deprecated IPv6 site-local
		"ff00::/8",           // multicast
	)
)

// IsPermanentMediaError reports whether a media fetch failure is non-transient and should not retry forever.
func IsPermanentMediaError(err error) bool {
	return errors.Is(err, ErrMediaNotFound) ||
		errors.Is(err, ErrMediaTooLarge) ||
		errors.Is(err, ErrMediaSecurity) ||
		errors.Is(err, ErrMediaPermanent)
}

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// DNSResolver resolves hostnames to IP addresses (injectable for tests).
type DNSResolver func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultDNSResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	return ips, nil
}

// ValidateIP rejects loopback, private, link-local, CGNAT, multicast, reserved,
// unspecified, and IPv4-mapped IPv6 non-public addresses.
func ValidateIP(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrMediaSecurity)
	}
	unmapped := addr.Unmap()
	if !unmapped.IsGlobalUnicast() || unmapped.IsPrivate() || unmapped.IsLoopback() ||
		unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() || unmapped.IsUnspecified() || unmapped.IsInterfaceLocalMulticast() {
		return fmt.Errorf("%w: blocked non-public IP %s", ErrMediaSecurity, unmapped)
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(unmapped) {
			return fmt.Errorf("%w: blocked reserved IP %s", ErrMediaSecurity, unmapped)
		}
	}
	return nil
}

func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if !dnsLabelRe.MatchString(label) {
			return false
		}
	}
	return true
}

// ValidateSteamMediaURL enforces strict HTTPS Steam CDN allowlist rules.
func ValidateSteamMediaURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty media URL", ErrMediaSecurity)
	}
	for _, r := range trimmed {
		if r < 32 || r == 127 {
			return "", fmt.Errorf("%w: media URL contains control characters", ErrMediaSecurity)
		}
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("%w: backslashes are forbidden in Steam media URLs", ErrMediaSecurity)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: malformed Steam media URL", ErrMediaSecurity)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", fmt.Errorf("%w: only https:// Steam media URLs are allowed", ErrMediaSecurity)
	}
	if parsed.User != nil || strings.Contains(parsed.Host, "@") {
		return "", fmt.Errorf("%w: media URL must not contain userinfo", ErrMediaSecurity)
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("%w: media URL must not contain fragments", ErrMediaSecurity)
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return "", fmt.Errorf("%w: non-standard port rejected: %s", ErrMediaSecurity, port)
	}

	rawHost := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if rawHost == "" || strings.HasSuffix(rawHost, ".") {
		return "", fmt.Errorf("%w: missing or invalid hostname", ErrMediaSecurity)
	}
	if len(rawHost) > MaxRawHostLen {
		return "", fmt.Errorf("%w: hostname exceeds max length", ErrMediaSecurity)
	}

	asciiHost, err := idna.Lookup.ToASCII(rawHost)
	if err != nil {
		return "", fmt.Errorf("%w: hostname failed IDNA encoding", ErrMediaSecurity)
	}
	asciiHost = strings.ToLower(asciiHost)

	if _, err := netip.ParseAddr(asciiHost); err == nil {
		return "", fmt.Errorf("%w: raw IP literal hostnames are forbidden", ErrMediaSecurity)
	}
	if !isValidHostname(asciiHost) {
		return "", fmt.Errorf("%w: invalid hostname syntax %q", ErrMediaSecurity, asciiHost)
	}

	parsed.Scheme = "https"
	parsed.Host = asciiHost
	normalized := parsed.String()

	if _, ok := exactAllowedHosts[asciiHost]; ok {
		return normalized, nil
	}
	for _, suffix := range allowedSuffixes {
		if strings.HasSuffix(asciiHost, suffix) && len(asciiHost) > len(suffix) {
			return normalized, nil
		}
	}
	return "", fmt.Errorf("%w: host %q is not on the Steam CDN allowlist", ErrMediaSecurity, asciiHost)
}

// NormalizeSteamMediaURL upgrades legacy http:// or // Steam CDN URLs to https://,
// strips fragments, and validates against the SSRF allowlist. Returns "" if rejected.
func NormalizeSteamMediaURL(rawURL string) string {
	candidate := strings.TrimSpace(rawURL)
	if candidate == "" || strings.Contains(candidate, `\`) {
		return ""
	}
	if strings.HasPrefix(candidate, "//") {
		candidate = "https:" + candidate
	} else if strings.HasPrefix(strings.ToLower(candidate), "http://") {
		candidate = "https://" + candidate[len("http://"):]
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return ""
	}
	if parsed.Fragment != "" {
		parsed.Fragment = ""
		candidate = parsed.String()
	}
	safe, err := ValidateSteamMediaURL(candidate)
	if err != nil {
		return ""
	}
	return safe
}

// ResolveAndValidateHost resolves host via DNS and validates every returned IP is public.
func ResolveAndValidateHost(ctx context.Context, host string, resolver DNSResolver) ([]netip.Addr, error) {
	if resolver == nil {
		resolver = defaultDNSResolver
	}
	ips, err := resolver(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("DNS lookup failed for %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: DNS lookup returned no addresses for %q", ErrMediaSecurity, host)
	}
	for _, ip := range ips {
		if err := ValidateIP(ip); err != nil {
			return nil, err
		}
	}
	return ips, nil
}

// Fetcher downloads Steam CDN media with DNS-pinned public IP enforcement and byte caps.
type Fetcher struct {
	client    *http.Client
	timeout   time.Duration
	maxBytes  int64
	userAgent string
	resolver  DNSResolver
}

// FetcherOption customizes a Fetcher (used in tests to inject HTTP clients or DNS resolvers).
type FetcherOption func(*Fetcher)

func WithHTTPClient(c *http.Client) FetcherOption {
	return func(f *Fetcher) { f.client = c }
}

func WithDNSResolver(r DNSResolver) FetcherOption {
	return func(f *Fetcher) { f.resolver = r }
}

func WithMaxBytes(maxBytes int64) FetcherOption {
	return func(f *Fetcher) {
		if maxBytes > 0 {
			f.maxBytes = maxBytes
		}
	}
}

func WithUserAgent(ua string) FetcherOption {
	return func(f *Fetcher) {
		if ua != "" {
			f.userAgent = ua
		}
	}
}

// NewFetcher constructs an SSRF-hardened Steam CDN fetcher with DNS-pinned DialContext.
func NewFetcher(timeout time.Duration, opts ...FetcherOption) *Fetcher {
	if timeout <= 0 {
		timeout = DefaultMediaTimeout
	}
	f := &Fetcher{
		timeout:   timeout,
		maxBytes:  DefaultMaxMediaBytes,
		userAgent: "steam.cubus.sh/0.1 (+https://steam.cubus.sh)",
		resolver:  defaultDNSResolver,
	}
	for _, opt := range opts {
		opt(f)
	}
	if f.client == nil {
		dialer := &net.Dialer{
			Timeout:   min(timeout, 10*time.Second),
			KeepAlive: 30 * time.Second,
		}
		tr := &http.Transport{
			Proxy:                 nil, // Never bypass SSRF controls via HTTP_PROXY.
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			MaxConnsPerHost:       32,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   min(timeout, 10*time.Second),
			ResponseHeaderTimeout: timeout,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if network != "tcp" && network != "tcp4" && network != "tcp6" {
					return nil, fmt.Errorf("%w: unsupported network %q", ErrMediaSecurity, network)
				}
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("%w: invalid dial address", ErrMediaSecurity)
				}
				if port != "443" {
					return nil, fmt.Errorf("%w: non-443 dial port rejected: %s", ErrMediaSecurity, port)
				}
				ips, err := ResolveAndValidateHost(ctx, host, f.resolver)
				if err != nil {
					return nil, err
				}
				// Dial the exact validated IP to prevent DNS rebinding; net/http uses original hostname for TLS SNI.
				var lastErr error
				for _, ip := range ips {
					conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
					if dialErr == nil {
						return conn, nil
					}
					lastErr = dialErr
				}
				return nil, lastErr
			},
		}
		f.client = &http.Client{
			Timeout:   timeout,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return f
}

// FetchBytes downloads bytes from an allowlisted Steam CDN URL.
func (f *Fetcher) FetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	data, ct, _, err := f.FetchBytesWithURL(ctx, rawURL, maxBytes)
	return data, ct, err
}

// FetchBytesWithURL downloads bytes, validating every redirect hop against the Steam CDN allowlist.
func (f *Fetcher) FetchBytesWithURL(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, string, error) {
	limit := f.maxBytes
	if maxBytes > 0 {
		limit = maxBytes
	}

	currentURL, err := ValidateSteamMediaURL(rawURL)
	if err != nil {
		return nil, "", "", err
	}
	visited := map[string]struct{}{currentURL: {}}

	for hop := 0; hop <= MaxRedirectHops; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, "", "", err
		}
		parsed, err := url.Parse(currentURL)
		if err != nil {
			return nil, "", "", fmt.Errorf("%w: invalid URL", ErrMediaSecurity)
		}
		if _, err := ResolveAndValidateHost(ctx, parsed.Hostname(), f.resolver); err != nil {
			return nil, "", "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return nil, "", "", err
		}
		req.Header.Set("User-Agent", f.userAgent)
		req.Header.Set("Accept-Encoding", "identity")

		resp, err := f.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", "", ctx.Err()
			}
			if errors.Is(err, ErrMediaSecurity) {
				return nil, "", "", err
			}
			return nil, "", "", fmt.Errorf("steam media network error: %w", err)
		}

		if resp.StatusCode == http.StatusMovedPermanently ||
			resp.StatusCode == http.StatusFound ||
			resp.StatusCode == http.StatusSeeOther ||
			resp.StatusCode == http.StatusTemporaryRedirect ||
			resp.StatusCode == http.StatusPermanentRedirect {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxErrorDrainBytes))
			resp.Body.Close()

			if hop >= MaxRedirectHops {
				return nil, "", "", fmt.Errorf("%w: too many redirects while fetching Steam media", ErrMediaPermanent)
			}
			if loc == "" {
				return nil, "", "", fmt.Errorf("%w: redirect response missing Location header", ErrMediaPermanent)
			}
			ref, err := url.Parse(loc)
			if err != nil {
				return nil, "", "", fmt.Errorf("%w: invalid redirect Location", ErrMediaSecurity)
			}
			nextURL := parsed.ResolveReference(ref).String()
			validated, err := ValidateSteamMediaURL(nextURL)
			if err != nil {
				return nil, "", "", err
			}
			if _, seen := visited[validated]; seen {
				return nil, "", "", fmt.Errorf("%w: redirect loop detected while fetching Steam media", ErrMediaPermanent)
			}
			visited[validated] = struct{}{}
			currentURL = validated
			continue
		}

		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxErrorDrainBytes))
			resp.Body.Close()
			return nil, "", "", fmt.Errorf("%w (HTTP %d)", ErrMediaNotFound, resp.StatusCode)
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxErrorDrainBytes))
			resp.Body.Close()
			return nil, "", "", fmt.Errorf("%w (HTTP %d)", ErrMediaPermanent, resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxErrorDrainBytes))
			resp.Body.Close()
			return nil, "", "", fmt.Errorf("steam media fetch returned HTTP %d", resp.StatusCode)
		}

		if cl := resp.Header.Get("Content-Length"); cl != "" {
			if parsedCL, err := strconv.ParseInt(strings.TrimSpace(cl), 10, 64); err == nil && parsedCL > limit {
				resp.Body.Close()
				return nil, "", "", fmt.Errorf("%w: Content-Length %d exceeds %d", ErrMediaTooLarge, parsedCL, limit)
			}
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, "", "", ctx.Err()
			}
			return nil, "", "", fmt.Errorf("failed reading Steam media body: %w", readErr)
		}
		if int64(len(data)) > limit {
			return nil, "", "", fmt.Errorf("%w: downloaded media exceeded %d bytes", ErrMediaTooLarge, limit)
		}

		ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		return data, ct, currentURL, nil
	}

	return nil, "", "", fmt.Errorf("%w: redirect loop exhausted", ErrMediaPermanent)
}

// FetchHLSSampleBytes safely downloads initial media segments from an HLS playlist
// via Fetcher so ffmpeg never performs any network I/O.
func (f *Fetcher) FetchHLSSampleBytes(ctx context.Context, m3u8URL string, maxSegments int, maxBytes int64) ([]byte, error) {
	if maxSegments <= 0 {
		maxSegments = 3
	}
	budget := f.maxBytes
	if maxBytes > 0 {
		budget = maxBytes
	}
	totalTimeout := 2 * f.timeout
	if totalTimeout <= 0 {
		totalTimeout = 2 * DefaultMediaTimeout
	}
	hlsCtx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()

	rawPlaylist, _, playlistURL, err := f.FetchBytesWithURL(hlsCtx, m3u8URL, min(budget, 512*1024))
	if err != nil {
		return nil, err
	}
	lines := nonEmptyLines(string(rawPlaylist))
	if variantURL := selectHLSVariantURL(playlistURL, lines); variantURL != "" {
		rawPlaylist, _, playlistURL, err = f.FetchBytesWithURL(hlsCtx, variantURL, min(budget, 512*1024))
		if err != nil {
			return nil, err
		}
		lines = nonEmptyLines(string(rawPlaylist))
	}

	base, err := url.Parse(playlistURL)
	if err != nil {
		return nil, err
	}

	var initURL string
	segmentURLs := make([]string, 0, maxSegments)
	for _, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			if uri := extractM3U8Attr(line, "URI"); uri != "" {
				resolved, err := resolveHLSRef(base, uri)
				if err != nil {
					return nil, err
				}
				initURL = resolved
			}
		} else if !strings.HasPrefix(line, "#") {
			resolved, err := resolveHLSRef(base, line)
			if err != nil {
				return nil, err
			}
			segmentURLs = append(segmentURLs, resolved)
			if len(segmentURLs) >= maxSegments {
				break
			}
		}
	}

	if len(segmentURLs) == 0 {
		return nil, fmt.Errorf("%w: HLS playlist contained no playable media segments", ErrMediaPermanent)
	}

	var buf bytes.Buffer
	if initURL != "" {
		seg, _, err := f.FetchBytes(hlsCtx, initURL, budget)
		if err != nil {
			return nil, err
		}
		buf.Write(seg)
	}
	for _, segURL := range segmentURLs {
		remaining := budget - int64(buf.Len())
		if remaining <= 0 {
			break
		}
		seg, _, err := f.FetchBytes(hlsCtx, segURL, remaining)
		if err != nil {
			return nil, err
		}
		buf.Write(seg)
	}
	return buf.Bytes(), nil
}

func resolveHLSRef(base *url.URL, rawRef string) (string, error) {
	ref, err := url.Parse(strings.TrimSpace(rawRef))
	if err != nil {
		return "", fmt.Errorf("%w: invalid HLS URI", ErrMediaSecurity)
	}
	return ValidateSteamMediaURL(base.ResolveReference(ref).String())
}

func nonEmptyLines(s string) []string {
	raw := strings.Split(s, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		t := strings.TrimSpace(line)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func extractM3U8Attr(line, attrName string) string {
	needle := attrName + `="`
	idx := strings.Index(line, needle)
	if idx < 0 {
		return ""
	}
	start := idx + len(needle)
	end := strings.IndexByte(line[start:], '"')
	if end < 0 {
		return ""
	}
	return line[start : start+end]
}

func selectHLSVariantURL(baseURL string, lines []string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") && strings.Contains(line, "TYPE=AUDIO") {
			if uri := extractM3U8Attr(line, "URI"); uri != "" {
				if ref, err := url.Parse(uri); err == nil {
					return base.ResolveReference(ref).String()
				}
			}
		}
	}
	for i, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") && i+1 < len(lines) {
			cand := lines[i+1]
			if !strings.HasPrefix(cand, "#") {
				if ref, err := url.Parse(cand); err == nil {
					return base.ResolveReference(ref).String()
				}
			}
		}
	}
	return ""
}

// PreparedImage contains a safely decoded, downscaled JPEG image.
type PreparedImage struct {
	JPEGBytes      []byte
	Width          int
	Height         int
	OriginalFormat string
}

// PrepareVisualImage validates pixel dimensions BEFORE decoding (pixel-bomb guard),
// decodes frame 0 of JPEG/PNG/WebP/GIF, downscales to <= maxEdge, and encodes as bounded JPEG.
func PrepareVisualImage(rawBytes []byte, maxEdge, maxEncodedBytes int) (PreparedImage, error) {
	if len(rawBytes) == 0 {
		return PreparedImage{}, errors.New("empty visual media payload")
	}
	if maxEdge <= 0 {
		maxEdge = MaxVisualEdgePx
	}
	if maxEncodedBytes <= 0 {
		maxEncodedBytes = MaxEncodedVisualBytes
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(rawBytes))
	if err != nil {
		return PreparedImage{}, fmt.Errorf("failed to inspect image header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return PreparedImage{}, errors.New("image has invalid dimensions")
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxVisualDecodePixels {
		return PreparedImage{}, fmt.Errorf("image exceeds max pixel limit (%dx%d > %d)", cfg.Width, cfg.Height, MaxVisualDecodePixels)
	}

	origFormat := strings.ToUpper(format)
	switch origFormat {
	case "JPEG", "PNG", "WEBP", "GIF":
	default:
		return PreparedImage{}, fmt.Errorf("unsupported image format %q", format)
	}

	img, _, err := image.Decode(bytes.NewReader(rawBytes))
	if err != nil {
		return PreparedImage{}, fmt.Errorf("failed to decode visual asset: %w", err)
	}

	scaled := downscaleImage(img, maxEdge)
	bounds := scaled.Bounds()
	outW, outH := bounds.Dx(), bounds.Dy()

	for _, quality := range []int{82, 68, 52} {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality}); err != nil {
			return PreparedImage{}, fmt.Errorf("jpeg encode failed: %w", err)
		}
		if buf.Len() <= maxEncodedBytes {
			return PreparedImage{
				JPEGBytes:      buf.Bytes(),
				Width:          outW,
				Height:         outH,
				OriginalFormat: origFormat,
			}, nil
		}
	}

	// Final fallback downscale for high-entropy noise images.
	smaller := downscaleImage(scaled, min(maxEdge, 768))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, smaller, &jpeg.Options{Quality: 50}); err != nil {
		return PreparedImage{}, fmt.Errorf("jpeg fallback encode failed: %w", err)
	}
	if buf.Len() > maxEncodedBytes {
		return PreparedImage{}, fmt.Errorf("encoded visual image (%d bytes) exceeded %d-byte limit", buf.Len(), maxEncodedBytes)
	}
	sb := smaller.Bounds()
	return PreparedImage{
		JPEGBytes:      buf.Bytes(),
		Width:          sb.Dx(),
		Height:         sb.Dy(),
		OriginalFormat: origFormat,
	}, nil
}

func downscaleImage(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxEdge && h <= maxEdge {
		return src
	}
	var newW, newH int
	if w >= h {
		newW = maxEdge
		newH = max(1, int(math.Round(float64(h)*float64(maxEdge)/float64(w))))
	} else {
		newH = maxEdge
		newW = max(1, int(math.Round(float64(w)*float64(maxEdge)/float64(h))))
	}
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

func sanitizeSuffix(suffix string) string {
	s := strings.ToLower(strings.TrimSpace(suffix))
	if len(s) < 2 || len(s) > 10 || s[0] != '.' {
		return ".bin"
	}
	for _, r := range s[1:] {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return ".bin"
		}
	}
	return s
}

func newFFmpegCmd(runCtx context.Context, args []string) *exec.Cmd {
	fullArgs := append([]string{
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-threads", "2",
		"-max_alloc", "67108864",
		"-probesize", "8M",
		"-analyzeduration", "5M",
		"-protocol_whitelist", "file,pipe",
		"-format_whitelist", FFmpegFormatWhitelist,
		"-codec_whitelist", FFmpegCodecWhitelist,
	}, args...)

	cmd := exec.CommandContext(runCtx, "ffmpeg", fullArgs...)
	// Isolate subprocess env so parent secrets are never exposed to ffmpeg.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func runFFmpeg(ctx context.Context, args []string, timeout time.Duration, maxStdout int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = FFmpegTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := newFFmpegCmd(runCtx, args)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to start ffmpeg: %w", err)
	}

	var stderrBuf bytes.Buffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, io.LimitReader(stderrPipe, MaxFFmpegStderrBytes))
		_, _ = io.Copy(io.Discard, stderrPipe)
	}()

	var stdoutData []byte
	var stdoutErr error
	if maxStdout > 0 {
		stdoutData, stdoutErr = io.ReadAll(io.LimitReader(stdoutPipe, maxStdout+1))
		_, _ = io.Copy(io.Discard, stdoutPipe)
	} else {
		_, _ = io.Copy(io.Discard, stdoutPipe)
	}
	<-stderrDone

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if runCtx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("ffmpeg timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() > 0 {
			return nil, fmt.Errorf("%w: ffmpeg failed: %v (%s)", ErrMediaPermanent, waitErr, msg)
		}
		return nil, fmt.Errorf("ffmpeg failed: %w (%s)", waitErr, msg)
	}
	if stdoutErr != nil {
		return nil, fmt.Errorf("failed reading ffmpeg stdout: %w", stdoutErr)
	}
	if maxStdout > 0 && int64(len(stdoutData)) > maxStdout {
		stdoutData = stdoutData[:maxStdout]
	}
	return stdoutData, nil
}

// ExtractKeyframesFromBytes extracts up to maxFrames JPEG keyframes from GIF/video bytes
// using transient temp storage deleted unconditionally via defer os.RemoveAll.
func ExtractKeyframesFromBytes(ctx context.Context, data []byte, suffix string, maxFrames int, timeout time.Duration) ([][]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	safeSuffix := sanitizeSuffix(suffix)
	clamped := max(1, min(maxFrames, 12))

	tmpDir, err := os.MkdirTemp("", "steam_frames_*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inputPath := filepath.Join(tmpDir, "input"+safeSuffix)
	if err := os.WriteFile(inputPath, data, 0o600); err != nil {
		return nil, fmt.Errorf("write temp input: %w", err)
	}
	outputPattern := filepath.Join(tmpDir, "frame_%02d.jpg")

	_, err = runFFmpeg(ctx, []string{
		"-y",
		"-i", inputPath,
		"-an", "-sn", "-dn",
		"-vf", "fps=1,scale='min(640,iw)':-2",
		"-frames:v", strconv.Itoa(clamped),
		"-q:v", "4",
		outputPattern,
	}, timeout, 0)
	if err != nil {
		return nil, err
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, "frame_*.jpg"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	if len(matches) > clamped {
		matches = matches[:clamped]
	}

	frames := make([][]byte, 0, len(matches))
	for _, fpath := range matches {
		raw, err := os.ReadFile(fpath)
		if err != nil {
			return nil, err
		}
		// Validate extracted frame is decodable and within pixel bounds.
		prep, err := PrepareVisualImage(raw, MaxVisualEdgePx, MaxEncodedVisualBytes)
		if err != nil {
			continue
		}
		frames = append(frames, prep.JPEGBytes)
	}
	return frames, nil
}

// ExtractAudioWaveform extracts mono 48kHz little-endian float32 PCM bytes from video/audio
// using transient temp storage deleted unconditionally via defer os.RemoveAll.
func ExtractAudioWaveform(ctx context.Context, data []byte, suffix string, sampleRate, maxDurationSeconds int, timeout time.Duration) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: cannot extract audio from empty media payload", ErrMediaPermanent)
	}
	if sampleRate <= 0 {
		sampleRate = 48_000
	}
	clampedDuration := max(1, min(maxDurationSeconds, 60))
	safeSuffix := sanitizeSuffix(suffix)

	tmpDir, err := os.MkdirTemp("", "steam_audio_*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inputPath := filepath.Join(tmpDir, "input"+safeSuffix)
	if err := os.WriteFile(inputPath, data, 0o600); err != nil {
		return nil, fmt.Errorf("write temp input: %w", err)
	}

	maxBytes := int64(sampleRate) * int64(clampedDuration) * 4
	if maxBytes > MaxFFmpegPCMBytes {
		maxBytes = MaxFFmpegPCMBytes
	}

	pcm, err := runFFmpeg(ctx, []string{
		"-i", inputPath,
		"-vn", "-sn", "-dn",
		"-t", strconv.Itoa(clampedDuration),
		"-ac", "1",
		"-ar", strconv.Itoa(sampleRate),
		"-f", "f32le",
		"pipe:1",
	}, timeout, maxBytes)
	if err != nil {
		return nil, err
	}

	usable := len(pcm) - (len(pcm) % 4)
	if usable <= 0 {
		return nil, fmt.Errorf("%w: media stream contained no usable audio track", ErrMediaPermanent)
	}
	pcm = pcm[:usable]

	// Verify finiteness of extracted float32 samples before sending to gpu-worker.
	for i := 0; i < len(pcm); i += 4 {
		bits := binary.LittleEndian.Uint32(pcm[i : i+4])
		v := math.Float32frombits(bits)
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, fmt.Errorf("%w: extracted audio waveform contains NaN or Inf sample", ErrMediaPermanent)
		}
	}
	return pcm, nil
}
