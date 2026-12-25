package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	MaxAllowedDBPoolSize = 20
	MinStorefrontDelayMS = 500
	MaxStorefrontDelayMS = 60_000
	DefaultPublicPort    = 8000
	DefaultAdminPort     = 9090
	DefaultPublicBaseURL = "http://127.0.0.1:8000"
	DefaultUserAgent     = "steam.cubus.sh/0.1 (+https://steam.cubus.sh)"
)

// Config holds immutable environment-driven runtime settings for steam.cubus.sh.
// Secret fields are redacted by String, GoString, and MarshalJSON.
type Config struct {
	// Database
	DBBrokerURL        string
	DatabaseURL        string // secret
	DBPoolMinConns     int32
	DBPoolMaxConns     int32
	DBPoolTimeout      time.Duration
	DBConnectTimeout   time.Duration
	DBStatementTimeout time.Duration

	// Centralized GPU Worker
	GPUWorkerURL     string
	GPUWorkerTimeout time.Duration
	TextModel        string
	VisualModel      string
	AudioModel       string

	// Steam API & Crawler
	SteamWebAPIKey                  string // secret
	SteamUserAgent                  string
	SteamDefaultDelayMS             int
	SteamAPIDelayMS                 int
	SteamMaxBackoff                 time.Duration
	SteamRequestTimeout             time.Duration
	CrawlerPollInterval             time.Duration
	CrawlerBrowseBatchSize          int
	CrawlerActiveRefreshDays        int
	CrawlerInactiveRefreshDays      int
	CrawlerIncrementalIntervalHours int
	CrawlerEnabledDefault           bool

	// Server & Auth
	PublicBaseURL     string
	PublicHost        string
	PublicPort        int
	AdminPort         int
	AdminBindCIDR     string
	AdminAllowCIDR    string
	AdminAPIToken     string // secret
	MCPBearerToken    string // secret
	MCPAllowAnonymous bool
	MCPGlobalRatePS   int
	MCPGlobalBurst    int

	// Background Embedder & Media
	EmbedderEnabledDefault  bool
	EmbedderTextBatchSize   int
	EmbedderVisualBatchSize int
	EmbedderAudioBatchSize  int
	EmbedderPollInterval    time.Duration
	MediaMaxBytes           int64
	MediaTimeout            time.Duration
	MaxVisualFramesPerTitle int
	AudioMaxDurationSeconds int
}

// Default returns Config populated with safe defaults.
func Default() Config {
	return Config{
		DBPoolMinConns:                  4,
		DBPoolMaxConns:                  16,
		DBPoolTimeout:                   10 * time.Second,
		DBConnectTimeout:                5 * time.Second,
		DBStatementTimeout:              30 * time.Second,
		GPUWorkerTimeout:                60 * time.Second,
		TextModel:                       "bge-m3",
		VisualModel:                     "siglip2",
		AudioModel:                      "clap",
		SteamUserAgent:                  DefaultUserAgent,
		SteamDefaultDelayMS:             1500,
		SteamAPIDelayMS:                 300,
		SteamMaxBackoff:                 300 * time.Second,
		SteamRequestTimeout:             20 * time.Second,
		CrawlerPollInterval:             15 * time.Second,
		CrawlerBrowseBatchSize:          50,
		CrawlerActiveRefreshDays:        14,
		CrawlerInactiveRefreshDays:      90,
		CrawlerIncrementalIntervalHours: 24,
		CrawlerEnabledDefault:           true,
		PublicBaseURL:                   DefaultPublicBaseURL,
		PublicHost:                      "0.0.0.0",
		PublicPort:                      DefaultPublicPort,
		AdminPort:                       DefaultAdminPort,
		MCPAllowAnonymous:               false,
		MCPGlobalRatePS:                 120,
		MCPGlobalBurst:                  240,
		EmbedderEnabledDefault:          false,
		EmbedderTextBatchSize:           32,
		EmbedderVisualBatchSize:         8,
		EmbedderAudioBatchSize:          8,
		EmbedderPollInterval:            15 * time.Second,
		MediaMaxBytes:                   25 * 1024 * 1024,
		MediaTimeout:                    15 * time.Second,
		MaxVisualFramesPerTitle:         8,
		AudioMaxDurationSeconds:         30,
	}
}

// LoadFromEnv loads configuration from os.Getenv.
func LoadFromEnv() (Config, error) {
	return Load(os.Getenv)
}

// Load parses and validates configuration using the supplied getenv function.
func Load(getenv func(string) string) (Config, error) {
	cfg := Default()
	var err error

	cfg.DBBrokerURL = strings.TrimSpace(getenv("DB_BROKER_URL"))
	cfg.DatabaseURL = strings.TrimSpace(getenv("DATABASE_URL"))

	poolMin, err := parseInt(getenv, "DB_POOL_MIN_SIZE", 4, 1, MaxAllowedDBPoolSize)
	if err != nil {
		return Config{}, err
	}
	poolMax, err := parseInt(getenv, "DB_POOL_MAX_SIZE", 16, 1, MaxAllowedDBPoolSize)
	if err != nil {
		return Config{}, err
	}
	if poolMin > poolMax {
		return Config{}, fmt.Errorf("DB_POOL_MIN_SIZE (%d) must be <= DB_POOL_MAX_SIZE (%d)", poolMin, poolMax)
	}
	cfg.DBPoolMinConns = int32(poolMin)
	cfg.DBPoolMaxConns = int32(poolMax)

	if cfg.DBPoolTimeout, err = parseSeconds(getenv, "DB_POOL_TIMEOUT_SECONDS", 10.0, 1.0, 120.0); err != nil {
		return Config{}, err
	}
	connectSec, err := parseInt(getenv, "DB_CONNECT_TIMEOUT_SECONDS", 5, 1, 60)
	if err != nil {
		return Config{}, err
	}
	cfg.DBConnectTimeout = time.Duration(connectSec) * time.Second
	stmtMS, err := parseInt(getenv, "DB_STATEMENT_TIMEOUT_MS", 30_000, 1000, 300_000)
	if err != nil {
		return Config{}, err
	}
	cfg.DBStatementTimeout = time.Duration(stmtMS) * time.Millisecond

	cfg.GPUWorkerURL = strings.TrimRight(strings.TrimSpace(getenv("GPU_WORKER_URL")), "/")
	if cfg.GPUWorkerURL != "" {
		if err := validateInternalURL("GPU_WORKER_URL", cfg.GPUWorkerURL); err != nil {
			return Config{}, err
		}
	}
	if cfg.GPUWorkerTimeout, err = parseSeconds(getenv, "GPU_WORKER_TIMEOUT_SECONDS", 60.0, 2.0, 300.0); err != nil {
		return Config{}, err
	}
	if v := strings.TrimSpace(getenv("TEXT_MODEL_ID")); v != "" {
		cfg.TextModel = v
	}
	if v := strings.TrimSpace(getenv("VISUAL_MODEL_ID")); v != "" {
		cfg.VisualModel = v
	}
	if v := strings.TrimSpace(getenv("AUDIO_MODEL_ID")); v != "" {
		cfg.AudioModel = v
	}

	cfg.SteamWebAPIKey = strings.TrimSpace(getenv("STEAM_WEB_API_KEY"))
	if ua := strings.TrimSpace(getenv("STEAM_USER_AGENT")); ua != "" {
		cfg.SteamUserAgent = ua
	}
	if cfg.SteamDefaultDelayMS, err = parseInt(getenv, "STEAM_DEFAULT_DELAY_MS", 1500, MinStorefrontDelayMS, MaxStorefrontDelayMS); err != nil {
		return Config{}, err
	}
	if cfg.SteamAPIDelayMS, err = parseInt(getenv, "STEAM_API_DELAY_MS", 300, 50, 10_000); err != nil {
		return Config{}, err
	}
	if cfg.SteamMaxBackoff, err = parseSeconds(getenv, "STEAM_MAX_BACKOFF_SECONDS", 300.0, 5.0, 3600.0); err != nil {
		return Config{}, err
	}
	if cfg.SteamRequestTimeout, err = parseSeconds(getenv, "STEAM_REQUEST_TIMEOUT_SECONDS", 20.0, 2.0, 120.0); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerPollInterval, err = parseSeconds(getenv, "CRAWLER_POLL_INTERVAL_SECONDS", 15.0, 1.0, 3600.0); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerBrowseBatchSize, err = parseInt(getenv, "CRAWLER_BROWSE_BATCH_SIZE", 50, 1, 100); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerActiveRefreshDays, err = parseInt(getenv, "CRAWLER_ACTIVE_REFRESH_DAYS", 14, 1, 365); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerInactiveRefreshDays, err = parseInt(getenv, "CRAWLER_INACTIVE_REFRESH_DAYS", 90, 1, 730); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerActiveRefreshDays > cfg.CrawlerInactiveRefreshDays {
		return Config{}, fmt.Errorf("CRAWLER_ACTIVE_REFRESH_DAYS (%d) must be <= CRAWLER_INACTIVE_REFRESH_DAYS (%d)", cfg.CrawlerActiveRefreshDays, cfg.CrawlerInactiveRefreshDays)
	}
	if cfg.CrawlerIncrementalIntervalHours, err = parseInt(getenv, "CRAWLER_INCREMENTAL_INTERVAL_HOURS", 24, 1, 168); err != nil {
		return Config{}, err
	}
	if cfg.CrawlerEnabledDefault, err = parseBool(getenv, "CRAWLER_ENABLED_DEFAULT", true); err != nil {
		return Config{}, err
	}

	if host := strings.TrimSpace(getenv("PUBLIC_HOST")); host != "" {
		cfg.PublicHost = host
	}
	if cfg.PublicPort, err = parseInt(getenv, "PUBLIC_PORT", DefaultPublicPort, 1, 65535); err != nil {
		return Config{}, err
	}
	if baseURL := strings.TrimSpace(getenv("PUBLIC_BASE_URL")); baseURL != "" {
		normBase, err := normalizePublicBaseURL(baseURL)
		if err != nil {
			return Config{}, err
		}
		cfg.PublicBaseURL = normBase
	} else {
		cfg.PublicBaseURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.PublicPort)
	}
	if cfg.AdminPort, err = parseInt(getenv, "ADMIN_PORT", DefaultAdminPort, 1, 65535); err != nil {
		return Config{}, err
	}
	cfg.AdminBindCIDR = strings.TrimSpace(getenv("ADMIN_BIND_CIDR"))
	cfg.AdminAllowCIDR = strings.TrimSpace(getenv("ADMIN_ALLOW_CIDR"))
	cfg.AdminAPIToken = strings.TrimSpace(getenv("ADMIN_API_TOKEN"))
	cfg.MCPBearerToken = strings.TrimSpace(getenv("MCP_BEARER_TOKEN"))
	if cfg.MCPAllowAnonymous, err = parseBool(getenv, "MCP_ALLOW_ANONYMOUS", false); err != nil {
		return Config{}, err
	}
	if cfg.MCPAllowAnonymous && cfg.MCPBearerToken != "" {
		return Config{}, fmt.Errorf("MCP_ALLOW_ANONYMOUS=true cannot be combined with non-empty MCP_BEARER_TOKEN")
	}
	if !cfg.MCPAllowAnonymous {
		if err := validatePublicBaseURLTransport(cfg.PublicBaseURL); err != nil {
			return Config{}, err
		}
	}
	if cfg.MCPGlobalRatePS, err = parseInt(getenv, "MCP_GLOBAL_RATE_PER_SEC", 120, 1, 10_000); err != nil {
		return Config{}, err
	}
	if cfg.MCPGlobalBurst, err = parseInt(getenv, "MCP_GLOBAL_BURST", 240, 5, 50_000); err != nil {
		return Config{}, err
	}

	if cfg.EmbedderEnabledDefault, err = parseBool(getenv, "EMBEDDER_ENABLED_DEFAULT", false); err != nil {
		return Config{}, err
	}
	if cfg.EmbedderTextBatchSize, err = parseInt(getenv, "EMBEDDER_TEXT_BATCH_SIZE", 32, 1, 64); err != nil {
		return Config{}, err
	}
	if cfg.EmbedderVisualBatchSize, err = parseInt(getenv, "EMBEDDER_VISUAL_BATCH_SIZE", 8, 1, 32); err != nil {
		return Config{}, err
	}
	if cfg.EmbedderAudioBatchSize, err = parseInt(getenv, "EMBEDDER_AUDIO_BATCH_SIZE", 8, 1, 16); err != nil {
		return Config{}, err
	}
	if cfg.EmbedderPollInterval, err = parseSeconds(getenv, "EMBEDDER_POLL_INTERVAL_SECONDS", 15.0, 1.0, 3600.0); err != nil {
		return Config{}, err
	}
	mediaMax, err := parseInt(getenv, "MEDIA_MAX_BYTES", 25*1024*1024, 1024*1024, 100*1024*1024)
	if err != nil {
		return Config{}, err
	}
	cfg.MediaMaxBytes = int64(mediaMax)
	if cfg.MediaTimeout, err = parseSeconds(getenv, "MEDIA_TIMEOUT_SECONDS", 15.0, 2.0, 120.0); err != nil {
		return Config{}, err
	}
	if cfg.MaxVisualFramesPerTitle, err = parseInt(getenv, "MAX_VISUAL_FRAMES_PER_TITLE", 8, 1, 24); err != nil {
		return Config{}, err
	}
	if cfg.AudioMaxDurationSeconds, err = parseInt(getenv, "AUDIO_MAX_DURATION_SECONDS", 30, 5, 60); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// String returns a redacted representation safe for logging.
func (c Config) String() string {
	return fmt.Sprintf(
		"Config{PublicBaseURL=%q Public=%s:%d AdminPort=%d AdminBindCIDR=%q DBBroker=%q DBPool=%d..%d GPUWorker=%q SteamKey=%s MCPToken=%s AdminToken=%s}",
		c.PublicBaseURL,
		c.PublicHost,
		c.PublicPort,
		c.AdminPort,
		c.AdminBindCIDR,
		c.DBBrokerURL,
		c.DBPoolMinConns,
		c.DBPoolMaxConns,
		c.GPUWorkerURL,
		redactState(c.SteamWebAPIKey),
		redactState(c.MCPBearerToken),
		redactState(c.AdminAPIToken),
	)
}

// GoString prevents %#v from exposing secret fields.
func (c Config) GoString() string {
	return c.String()
}

// MarshalJSON serializes non-secret config fields only.
func (c Config) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"public_base_url":    c.PublicBaseURL,
		"public_host":        c.PublicHost,
		"public_port":        c.PublicPort,
		"admin_port":         c.AdminPort,
		"admin_bind_cidr":    c.AdminBindCIDR,
		"db_broker_url":      c.DBBrokerURL,
		"database_url":       redactState(c.DatabaseURL),
		"gpu_worker_url":     c.GPUWorkerURL,
		"steam_web_api_key":  redactState(c.SteamWebAPIKey),
		"admin_api_token":    redactState(c.AdminAPIToken),
		"mcp_bearer_token":   redactState(c.MCPBearerToken),
		"mcp_allow_anon":     c.MCPAllowAnonymous,
		"mcp_global_rate_ps": c.MCPGlobalRatePS,
		"mcp_global_burst":   c.MCPGlobalBurst,
		"db_pool_min_conns":  c.DBPoolMinConns,
		"db_pool_max_conns":  c.DBPoolMaxConns,
		"text_model":         c.TextModel,
		"visual_model":       c.VisualModel,
		"audio_model":        c.AudioModel,
		"crawler_enabled":    c.CrawlerEnabledDefault,
		"embedder_enabled":   c.EmbedderEnabledDefault,
		"storefront_delayms": c.SteamDefaultDelayMS,
	})
}

func redactState(secret string) string {
	if secret == "" {
		return "<unset>"
	}
	return "[redacted]"
}

func normalizePublicBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("PUBLIC_BASE_URL is not a valid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if (scheme != "http" && scheme != "https") || host == "" {
		return "", fmt.Errorf("PUBLIC_BASE_URL must be an http:// or https:// URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("PUBLIC_BASE_URL must be a bare origin without path, credentials, query, or fragment")
	}
	port := u.Port()
	if port != "" {
		p, perr := strconv.Atoi(port)
		if perr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("PUBLIC_BASE_URL has invalid port %q", port)
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("PUBLIC_BASE_URL has empty port")
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	return scheme + "://" + authority, nil
}

func validatePublicBaseURLTransport(normalized string) error {
	u, err := url.Parse(normalized)
	if err != nil {
		return fmt.Errorf("PUBLIC_BASE_URL is not a valid URL: %w", err)
	}
	if strings.EqualFold(u.Scheme, "https") {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return nil
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.IsLoopback() {
		return nil
	}
	return fmt.Errorf("PUBLIC_BASE_URL must use https:// (or loopback http://) when MCP_ALLOW_ANONYMOUS is false")
}

func validateInternalURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: %w", name, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("%s must be an http:// or https:// URL", name)
	}
	if u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%s must not contain credentials or URL fragments", name)
	}
	return nil
}

func parseInt(getenv func(string) string, key string, def, minVal, maxVal int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if v < minVal {
		return 0, fmt.Errorf("%s must be >= %d", key, minVal)
	}
	if v > maxVal {
		return 0, fmt.Errorf("%s must be <= %d", key, maxVal)
	}
	return v, nil
}

func parseSeconds(getenv func(string) string, key string, def, minVal, maxVal float64) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return time.Duration(def * float64(time.Second)), nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%s must be a finite number", key)
	}
	if v < minVal {
		return 0, fmt.Errorf("%s must be >= %g", key, minVal)
	}
	if v > maxVal {
		return 0, fmt.Errorf("%s must be <= %g", key, maxVal)
	}
	return time.Duration(v * float64(time.Second)), nil
}

func parseBool(getenv func(string) string, key string, def bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(getenv(key)))
	if raw == "" {
		return def, nil
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be a boolean (true/false)", key)
	}
}
