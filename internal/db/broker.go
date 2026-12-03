package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	MaxBrokerResponseBytes = 64 << 10 // 64 KiB
	MaxBrokerRetryDelay    = 10 * time.Second
	DefaultBrokerAttempts  = 5
)

type brokerDBConfig struct {
	Database string `json:"database"`
	Username string `json:"username"`
	Password string `json:"password"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	URL      string `json:"url"`
}

// BrokerOptions allows deterministic testing of ResolveDatabaseURL.
type BrokerOptions struct {
	MaxAttempts int
	Timeout     time.Duration
	Client      *http.Client
	SleepFn     func(context.Context, time.Duration) error
	JitterFn    func() time.Duration
}

// ResolveDatabaseURL resolves the PostgreSQL DSN via DB_BROKER_URL (strict precedence)
// or falls back to DATABASE_URL for standalone local development.
// Returned credentials and DSNs are never logged or embedded in error messages.
func ResolveDatabaseURL(ctx context.Context, brokerURL, databaseURL string, opts *BrokerOptions) (string, error) {
	broker := strings.TrimSpace(brokerURL)
	if broker == "" {
		dsn := strings.TrimSpace(databaseURL)
		if dsn == "" {
			return "", errors.New("set DB_BROKER_URL or DATABASE_URL before starting the server")
		}
		if !isPostgresDSN(dsn) {
			return "", errors.New("DATABASE_URL must start with postgresql:// or postgres://")
		}
		return dsn, nil
	}

	if err := validateBrokerURL(broker); err != nil {
		return "", err
	}

	maxAttempts := DefaultBrokerAttempts
	timeout := 10 * time.Second
	var client *http.Client
	sleepFn := sleepContext
	jitterFn := func() time.Duration {
		return time.Duration(rand.Float64() * float64(250*time.Millisecond))
	}

	if opts != nil {
		if opts.MaxAttempts > 0 {
			maxAttempts = opts.MaxAttempts
		}
		if opts.Timeout > 0 {
			timeout = opts.Timeout
		}
		if opts.Client != nil {
			client = opts.Client
		}
		if opts.SleepFn != nil {
			sleepFn = opts.SleepFn
		}
		if opts.JitterFn != nil {
			jitterFn = opts.JitterFn
		}
	}

	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil // Never send internal db-broker requests through HTTP_PROXY.
		client = &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	lastReason := "unknown error"
	for attempt := range maxAttempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, broker, strings.NewReader("{}"))
		if err != nil {
			return "", fmt.Errorf("failed to construct db-broker request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		var delay time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastReason = "network/transport error"
			delay = min(time.Duration(500<<attempt)*time.Millisecond, MaxBrokerRetryDelay)
		} else {
			status := resp.StatusCode
			retryAfter := parseRetryAfterSeconds(resp.Header.Get("Retry-After"))
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxBrokerResponseBytes+1))
			resp.Body.Close()

			if status == http.StatusOK {
				if readErr != nil {
					return "", errors.New("failed to read db-broker response body")
				}
				if len(raw) > MaxBrokerResponseBytes {
					return "", errors.New("db-broker response exceeded maximum size")
				}
				var cfg brokerDBConfig
				if err := json.Unmarshal(raw, &cfg); err != nil {
					return "", errors.New("db-broker returned malformed JSON")
				}
				dsn := strings.TrimSpace(cfg.URL)
				if !isPostgresDSN(dsn) {
					return "", errors.New("db-broker response did not include a valid PostgreSQL URL")
				}
				slog.Info("resolved PostgreSQL credentials from db-broker",
					"database", cfg.Database,
					"host", cfg.Host,
				)
				return dsn, nil
			}

			// Fail fast on 400, 403, 409, and all non-429 3xx/4xx responses (including redirects).
			if isBrokerFailFast(status) {
				return "", fmt.Errorf("db-broker rejected credential request (HTTP %d)", status)
			}
			lastReason = fmt.Sprintf("HTTP %d", status)
			if retryAfter > 0 {
				delay = retryAfter
			} else {
				delay = min(time.Duration(500<<attempt)*time.Millisecond, MaxBrokerRetryDelay)
			}
		}

		if attempt == maxAttempts-1 {
			break
		}
		if err := sleepFn(ctx, delay+jitterFn()); err != nil {
			return "", err
		}
	}

	return "", fmt.Errorf("failed to resolve PostgreSQL credentials from db-broker after %d attempts (%s)", maxAttempts, lastReason)
}

func isPostgresDSN(s string) bool {
	return strings.HasPrefix(s, "postgresql://") || strings.HasPrefix(s, "postgres://")
}

func validateBrokerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("DB_BROKER_URL is not a valid URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("DB_BROKER_URL must be an http:// or https:// URL")
	}
	if u.User != nil || u.Fragment != "" {
		return errors.New("DB_BROKER_URL must not contain credentials or URL fragments")
	}
	return nil
}

func isBrokerFailFast(status int) bool {
	if status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusConflict {
		return true
	}
	if status >= 300 && status < 500 && status != http.StatusTooManyRequests {
		return true
	}
	return false
}

func parseRetryAfterSeconds(raw string) time.Duration {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return 0
	}
	secs, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
		return 0
	}
	if secs >= MaxBrokerRetryDelay.Seconds() {
		return MaxBrokerRetryDelay
	}
	return time.Duration(secs * float64(time.Second))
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
