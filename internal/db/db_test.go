package db

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveDatabaseURLPrecedenceAndRetry(t *testing.T) {
	ctx := context.Background()

	// Fallback to DATABASE_URL when DB_BROKER_URL is unset.
	dsn, err := ResolveDatabaseURL(ctx, "", "postgresql://user:pass@localhost:5432/steam?sslmode=disable", nil)
	if err != nil {
		t.Fatalf("fallback failed: %v", err)
	}
	if !strings.HasPrefix(dsn, "postgresql://") {
		t.Fatalf("unexpected dsn: %q", dsn)
	}

	// Missing both fails.
	if _, err := ResolveDatabaseURL(ctx, "", "", nil); err == nil {
		t.Fatal("expected error when both URLs unset")
	}

	// Invalid DATABASE_URL fails.
	if _, err := ResolveDatabaseURL(ctx, "", "mysql://localhost/steam", nil); err == nil {
		t.Fatal("expected error for non-postgres DSN")
	}

	// DB_BROKER_URL retries 503 with Retry-After then succeeds and takes precedence over DATABASE_URL.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		n := calls.Add(1)
		if n < 3 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"busy"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"database": "svc_steam",
			"username": "svc_steam",
			"password": "super-secret-broker-password",
			"host":     "postgres",
			"port":     5432,
			"url":      "postgresql://svc_steam:super-secret-broker-password@postgres:5432/svc_steam?sslmode=disable",
		})
	}))
	defer srv.Close()

	var sleeps int
	got, err := ResolveDatabaseURL(ctx, srv.URL, "postgresql://ignored@localhost/ignored", &BrokerOptions{
		MaxAttempts: 5,
		Client:      srv.Client(),
		SleepFn: func(context.Context, time.Duration) error {
			sleeps++
			return nil
		},
		JitterFn: func() time.Duration { return 0 },
	})
	if err != nil {
		t.Fatalf("broker resolution failed: %v", err)
	}
	if !strings.Contains(got, "svc_steam") || sleeps != 2 {
		t.Fatalf("unexpected broker result=%q sleeps=%d", got, sleeps)
	}
}

func TestResolveDatabaseURLFailFastAndSecurity(t *testing.T) {
	ctx := context.Background()

	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusFound} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if status == http.StatusFound {
				w.Header().Set("Location", "http://127.0.0.1/evil")
			}
			w.WriteHeader(status)
		}))
		client := srv.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		_, err := ResolveDatabaseURL(ctx, srv.URL, "", &BrokerOptions{
			MaxAttempts: 5,
			Client:      client,
			SleepFn:     func(context.Context, time.Duration) error { return nil },
			JitterFn:    func() time.Duration { return 0 },
		})
		srv.Close()
		if err == nil {
			t.Fatalf("expected fail-fast error for HTTP %d", status)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 call on fail-fast HTTP %d, got %d", status, calls.Load())
		}
	}

	// Reject broker URL with credentials or fragment.
	if _, err := ResolveDatabaseURL(ctx, "http://u:p@db-broker:8080/v1/database", "", nil); err == nil {
		t.Fatal("expected error for credentials in DB_BROKER_URL")
	}
	if _, err := ResolveDatabaseURL(ctx, "http://db-broker:8080/v1/database#frag", "", nil); err == nil {
		t.Fatal("expected error for fragment in DB_BROKER_URL")
	}
}

func TestFormatHalfvec(t *testing.T) {
	lit, err := FormatHalfvec([]float32{0.5, -1.25, 0}, 3)
	if err != nil {
		t.Fatalf("FormatHalfvec failed: %v", err)
	}
	if lit != "[0.5,-1.25,0]" {
		t.Fatalf("unexpected literal: %q", lit)
	}
	if _, err := FormatHalfvec([]float32{0.5}, 3); err == nil {
		t.Fatal("expected dimension mismatch error")
	}
	if _, err := FormatHalfvec([]float32{float32(math.NaN())}, 1); err == nil {
		t.Fatal("expected NaN error")
	}
	if _, err := FormatHalfvec([]float32{float32(math.Inf(1))}, 1); err == nil {
		t.Fatal("expected Inf error")
	}
	if _, err := FormatHalfvec(nil, 0); err == nil {
		t.Fatal("expected empty vector error")
	}
	if got := parseRetryAfterSeconds("1e12"); got != MaxBrokerRetryDelay {
		t.Fatalf("expected huge Retry-After clamped to %v, got %v", MaxBrokerRetryDelay, got)
	}
}

func TestMigrationDDLInvariants(t *testing.T) {
	joined := strings.Join(append(ExtensionStatements, SchemaStatements...), "\n")
	for _, needle := range []string{
		"CREATE EXTENSION IF NOT EXISTS vector",
		"CREATE EXTENSION IF NOT EXISTS pg_trgm",
		"halfvec(1024)",
		"halfvec(768)",
		"halfvec(512)",
		"USING hnsw (embedding halfvec_cosine_ops)",
		"DROP COLUMN IF EXISTS embedder_device",
		"CREATE TABLE IF NOT EXISTS users",
		"CREATE TABLE IF NOT EXISTS user_sessions",
		"CREATE TABLE IF NOT EXISTS oauth_clients",
		"CREATE TABLE IF NOT EXISTS oauth_auth_codes",
		"CREATE TABLE IF NOT EXISTS oauth_tokens",
	} {
		if !strings.Contains(joined, needle) {
			t.Fatalf("migration DDL missing %q", needle)
		}
	}
}
