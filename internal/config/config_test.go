package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load(mapEnv(map[string]string{}))
	if err != nil {
		t.Fatalf("Load defaults failed: %v", err)
	}
	if cfg.PublicPort != 8000 || cfg.AdminPort != 9090 {
		t.Fatalf("unexpected default ports: %d / %d", cfg.PublicPort, cfg.AdminPort)
	}
	if cfg.PublicBaseURL != "http://127.0.0.1:8000" {
		t.Fatalf("unexpected default PUBLIC_BASE_URL: %q", cfg.PublicBaseURL)
	}
	if cfg.DBPoolMaxConns != 16 || cfg.DBPoolMinConns != 4 {
		t.Fatalf("unexpected default pool bounds: %d..%d", cfg.DBPoolMinConns, cfg.DBPoolMaxConns)
	}
	if cfg.TextModel != "bge-m3" || cfg.VisualModel != "siglip2" || cfg.AudioModel != "clap" {
		t.Fatalf("unexpected default models: %s %s %s", cfg.TextModel, cfg.VisualModel, cfg.AudioModel)
	}

	cfg2, err := Load(mapEnv(map[string]string{
		"PUBLIC_BASE_URL":            "HTTPS://STEAM.CUBUS.SH:443/",
		"GPU_WORKER_URL":             "http://gpu-worker:8080/",
		"DB_POOL_MIN_SIZE":           "2",
		"DB_POOL_MAX_SIZE":           "10",
		"STEAM_DEFAULT_DELAY_MS":     "2500",
		"EMBEDDER_ENABLED_DEFAULT":   "true",
		"CRAWLER_ENABLED_DEFAULT":    "false",
		"EMBEDDER_TEXT_BATCH_SIZE":   "64",
		"EMBEDDER_VISUAL_BATCH_SIZE": "16",
		"EMBEDDER_AUDIO_BATCH_SIZE":  "8",
		"STEAM_WEB_API_KEY":          "super-secret-steam-key",
		"MCP_BEARER_TOKEN":           "super-secret-mcp-token-1234",
		"ADMIN_API_TOKEN":            "super-secret-admin-token-1234",
		"DATABASE_URL":               "postgresql://u:secret-db-pass@localhost:5432/steam",
	}))
	if err != nil {
		t.Fatalf("Load overrides failed: %v", err)
	}
	if cfg2.PublicBaseURL != "https://steam.cubus.sh" {
		t.Fatalf("expected PUBLIC_BASE_URL trailing slash trimmed, got %q", cfg2.PublicBaseURL)
	}
	if cfg2.GPUWorkerURL != "http://gpu-worker:8080" {
		t.Fatalf("expected trailing slash trimmed, got %q", cfg2.GPUWorkerURL)
	}
	if !cfg2.EmbedderEnabledDefault || cfg2.CrawlerEnabledDefault {
		t.Fatalf("unexpected bool defaults")
	}

	// Ensure secrets never leak via String(), %#v, or JSON.
	for _, out := range []string{cfg2.String(), fmt.Sprintf("%#v", cfg2)} {
		for _, secret := range []string{"super-secret-steam-key", "super-secret-mcp-token-1234", "super-secret-admin-token-1234", "secret-db-pass"} {
			if strings.Contains(out, secret) {
				t.Fatalf("secret %q leaked in output: %s", secret, out)
			}
		}
	}
	rawJSON, err := json.Marshal(cfg2)
	if err != nil {
		t.Fatalf("MarshalJSON failed: %v", err)
	}
	for _, secret := range []string{"super-secret-steam-key", "super-secret-mcp-token-1234", "super-secret-admin-token-1234", "secret-db-pass"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("secret %q leaked in JSON: %s", secret, string(rawJSON))
		}
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"pool max too high", map[string]string{"DB_POOL_MAX_SIZE": "21"}},
		{"pool min > max", map[string]string{"DB_POOL_MIN_SIZE": "6", "DB_POOL_MAX_SIZE": "4"}},
		{"delay too low", map[string]string{"STEAM_DEFAULT_DELAY_MS": "499"}},
		{"delay too high", map[string]string{"STEAM_DEFAULT_DELAY_MS": "60001"}},
		{"bad gpu worker scheme", map[string]string{"GPU_WORKER_URL": "ftp://gpu-worker:8080"}},
		{"bad public base url scheme", map[string]string{"PUBLIC_BASE_URL": "ftp://steam.cubus.sh"}},
		{"public base url with path", map[string]string{"PUBLIC_BASE_URL": "https://steam.cubus.sh/sub"}},
		{"public base url with userinfo", map[string]string{"PUBLIC_BASE_URL": "https://u:p@steam.cubus.sh"}},
		{"gpu worker userinfo", map[string]string{"GPU_WORKER_URL": "http://u:p@gpu-worker:8080"}},
		{"gpu worker fragment", map[string]string{"GPU_WORKER_URL": "http://gpu-worker:8080#x"}},
		{"bad bool", map[string]string{"CRAWLER_ENABLED_DEFAULT": "maybe"}},
		{"audio duration > 60", map[string]string{"AUDIO_MAX_DURATION_SECONDS": "61"}},
		{"NaN seconds", map[string]string{"CRAWLER_POLL_INTERVAL_SECONDS": "NaN"}},
		{"Inf seconds", map[string]string{"GPU_WORKER_TIMEOUT_SECONDS": "+Inf"}},
		{"anonymous with bearer token", map[string]string{"MCP_ALLOW_ANONYMOUS": "true", "MCP_BEARER_TOKEN": "some-static-bearer-token"}},
		{"non-loopback http public base url with auth", map[string]string{"PUBLIC_BASE_URL": "http://steam.cubus.sh", "MCP_ALLOW_ANONYMOUS": "false"}},
		{"active refresh days > inactive refresh days", map[string]string{"CRAWLER_ACTIVE_REFRESH_DAYS": "100", "CRAWLER_INACTIVE_REFRESH_DAYS": "30"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(mapEnv(tc.env)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Loopback HTTP with auth enabled and non-loopback HTTP with anonymous mode are allowed.
	for _, env := range []map[string]string{
		{"PUBLIC_BASE_URL": "http://localhost:8000", "MCP_ALLOW_ANONYMOUS": "false"},
		{"PUBLIC_BASE_URL": "http://[::1]:8000", "MCP_ALLOW_ANONYMOUS": "false"},
		{"PUBLIC_BASE_URL": "http://steam.cubus.sh", "MCP_ALLOW_ANONYMOUS": "true"},
	} {
		if _, err := Load(mapEnv(env)); err != nil {
			t.Fatalf("expected valid config for %v, got %v", env, err)
		}
	}
}
