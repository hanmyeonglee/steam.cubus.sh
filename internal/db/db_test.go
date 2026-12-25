package db

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"steam.cubus.sh/internal/config"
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
	allStmts := []string{SchemaMigrationsTableDDL}
	for _, m := range Migrations {
		allStmts = append(allStmts, m.Statements...)
	}
	joined := strings.Join(allStmts, "\n")
	for _, needle := range []string{
		"CREATE TABLE IF NOT EXISTS schema_migrations",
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
		"DROP INDEX IF EXISTS idx_titles_reviews_total",
		"DROP INDEX IF EXISTS idx_title_embeddings_visual_appid",
		"idx_reviews_appid_votes",
		"idx_crawl_state_refresh_due",
		"idx_oauth_tokens_refresh_exp",
		"idx_oauth_auth_codes_user_id",
		"idx_oauth_auth_codes_client_id",
		"idx_oauth_clients_reap",
	} {
		if !strings.Contains(joined, needle) {
			t.Fatalf("migration DDL missing %q", needle)
		}
	}

	schemaOnly := strings.Join(SchemaStatements, "\n")
	for _, redundant := range []string{
		"CREATE INDEX IF NOT EXISTS idx_titles_reviews_total",
		"CREATE INDEX IF NOT EXISTS idx_title_embeddings_visual_appid",
	} {
		if strings.Contains(schemaOnly, redundant) {
			t.Fatalf("baseline SchemaStatements should not create redundant index: %q", redundant)
		}
	}
}

func TestNewHalfVector(t *testing.T) {
	src := []float32{0.5, -1.25, 0}
	hv, err := NewHalfVector(src, 3)
	if err != nil {
		t.Fatalf("NewHalfVector failed: %v", err)
	}
	src[0] = 99
	if hv.Slice()[0] != 0.5 {
		t.Fatalf("NewHalfVector should copy input slice, got %v", hv.Slice())
	}
	if _, err := NewHalfVector([]float32{0.5}, 3); err == nil {
		t.Fatal("expected dimension mismatch error")
	}
	if _, err := NewHalfVector([]float32{float32(math.NaN())}, 1); err == nil {
		t.Fatal("expected NaN error")
	}
	if _, err := NewHalfVector([]float32{float32(math.Inf(-1))}, 1); err == nil {
		t.Fatal("expected Inf error")
	}
	if _, err := NewHalfVector(nil, 0); err == nil {
		t.Fatal("expected empty vector error")
	}
}

func TestConfigurePoolConfig(t *testing.T) {
	cfg := config.Default()
	cfg.DBPoolMinConns = 2
	cfg.DBPoolMaxConns = 12
	cfg.DBConnectTimeout = 7 * time.Second
	cfg.DBStatementTimeout = 25 * time.Second

	poolCfg, err := pgxpool.ParseConfig("postgresql://user:pass@localhost:5432/steam?sslmode=disable")
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}
	configurePoolConfig(poolCfg, cfg)

	if poolCfg.MinConns != 2 || poolCfg.MaxConns != 12 {
		t.Fatalf("unexpected pool bounds: %d..%d", poolCfg.MinConns, poolCfg.MaxConns)
	}
	if poolCfg.MaxConnLifetime != 30*time.Minute {
		t.Fatalf("expected MaxConnLifetime=30m, got %v", poolCfg.MaxConnLifetime)
	}
	if poolCfg.MaxConnLifetimeJitter != 5*time.Minute {
		t.Fatalf("expected MaxConnLifetimeJitter=5m, got %v", poolCfg.MaxConnLifetimeJitter)
	}
	if poolCfg.MaxConnIdleTime != 10*time.Minute {
		t.Fatalf("expected MaxConnIdleTime=10m, got %v", poolCfg.MaxConnIdleTime)
	}
	if got := poolCfg.ConnConfig.RuntimeParams["lock_timeout"]; got != "5s" {
		t.Fatalf("expected RuntimeParams[lock_timeout]=5s, got %q", got)
	}
	if got := poolCfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "25000ms" {
		t.Fatalf("expected RuntimeParams[statement_timeout]=25000ms, got %q", got)
	}
	if poolCfg.AfterConnect == nil {
		t.Fatal("expected AfterConnect to register pgvector types")
	}
}

type fakeRollbackTx struct {
	pgx.Tx
	called      bool
	ctxErr      error
	hasDeadline bool
}

func (f *fakeRollbackTx) Rollback(ctx context.Context) error {
	f.called = true
	f.ctxErr = ctx.Err()
	_, f.hasDeadline = ctx.Deadline()
	return nil
}

func TestRollbackTxDetachesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tx := &fakeRollbackTx{}
	RollbackTx(ctx, tx)
	if !tx.called {
		t.Fatal("expected Rollback to be called")
	}
	if tx.ctxErr != nil {
		t.Fatalf("expected detached non-canceled rollback context, got err=%v", tx.ctxErr)
	}
	if !tx.hasDeadline {
		t.Fatal("expected bounded deadline on rollback context")
	}
}

func TestStartupRetryAndErrorSanitization(t *testing.T) {
	pgStarting := &pgconn.PgError{Code: "57P03", Message: "secret://password@host"}
	pgAuthFail := &pgconn.PgError{Code: "28P01", Message: "password authentication failed for secret"}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

	if got := sanitizePGError(pgStarting); got != "pg_sqlstate_57P03" {
		t.Fatalf("unexpected sanitized error: %q", got)
	}
	if strings.Contains(sanitizePGError(pgAuthFail), "secret") {
		t.Fatal("sanitized error must never include raw error messages")
	}
	if got := sanitizePGError(dialErr); got != "net_dial" {
		t.Fatalf("unexpected sanitized dial error: %q", got)
	}
	if !isTransientStartupError(pgStarting) || !isTransientStartupError(dialErr) || !isTransientStartupError(io.EOF) {
		t.Fatal("expected 57P03, dial error, and EOF to be transient")
	}
	if isTransientStartupError(pgAuthFail) || isTransientStartupError(context.Canceled) {
		t.Fatal("expected auth failure and context.Canceled to fail fast")
	}

	var attempts int
	err := retryStartup(context.Background(), "test_transient", 5, func(context.Context, time.Duration) error { return nil }, func(context.Context) error {
		attempts++
		if attempts < 3 {
			return pgStarting
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("expected success on 3rd attempt, got err=%v attempts=%d", err, attempts)
	}

	attempts = 0
	err = retryStartup(context.Background(), "test_failfast", 5, func(context.Context, time.Duration) error { return nil }, func(context.Context) error {
		attempts++
		return pgAuthFail
	})
	if !errors.Is(err, pgAuthFail) || attempts != 1 {
		t.Fatalf("expected fail-fast in 1 attempt, got err=%v attempts=%d", err, attempts)
	}
}

type fakeVersionRows struct {
	pgx.Rows
	versions []string
	idx      int
}

func (r *fakeVersionRows) Next() bool {
	if r.idx >= len(r.versions) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeVersionRows) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.versions[r.idx-1]
	return nil
}

func (r *fakeVersionRows) Close()     {}
func (r *fakeVersionRows) Err() error { return nil }

type fakeMigrationTx struct {
	applied map[string]bool
	execs   []string
}

func (f *fakeMigrationTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	if strings.HasPrefix(sql, "INSERT INTO schema_migrations") && len(args) == 1 {
		f.applied[args[0].(string)] = true
	}
	return pgconn.CommandTag{}, nil
}

func (f *fakeMigrationTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	versions := make([]string, 0, len(f.applied))
	for v := range f.applied {
		versions = append(versions, v)
	}
	return &fakeVersionRows{versions: versions}, nil
}

func TestApplyMigrationsVersionGuard(t *testing.T) {
	migs := []Migration{
		{Version: "0001_init", Statements: []string{"CREATE TABLE t (id int);", "ALTER TABLE t DROP COLUMN IF EXISTS old;"}},
		{Version: "0002_idx", Statements: []string{"CREATE INDEX idx_t ON t (id);"}},
	}
	tx := &fakeMigrationTx{applied: make(map[string]bool)}

	applied1, err := applyMigrations(context.Background(), tx, migs)
	if err != nil {
		t.Fatalf("first applyMigrations failed: %v", err)
	}
	if applied1 != 2 {
		t.Fatalf("expected 2 applied migrations on first boot, got %d", applied1)
	}

	// Second boot must skip all DDL statements and only ensure schema_migrations exists.
	tx.execs = nil
	applied2, err := applyMigrations(context.Background(), tx, migs)
	if err != nil {
		t.Fatalf("second applyMigrations failed: %v", err)
	}
	if applied2 != 0 {
		t.Fatalf("expected 0 applied migrations on second boot, got %d", applied2)
	}
	if len(tx.execs) != 1 || tx.execs[0] != SchemaMigrationsTableDDL {
		t.Fatalf("expected only schema_migrations table check on second boot, got execs=%v", tx.execs)
	}
}

func TestAuthQueryInvariants(t *testing.T) {
	for name, sql := range map[string]string{
		"GetUserSession":       sqlGetUserSession,
		"GetActiveAccessToken": sqlGetActiveAccessToken,
		"RotateLockUser":       sqlRotateLockUser,
	} {
		if strings.Contains(strings.ToLower(sql), "password_hash") {
			t.Fatalf("%s must not select password_hash", name)
		}
	}
	if !strings.Contains(strings.ToUpper(sqlRotateLockUser), "FOR SHARE") {
		t.Fatalf("RotateRefreshToken user lock query must use FOR SHARE: %s", sqlRotateLockUser)
	}
	if strings.Contains(strings.ToUpper(sqlRotateLookupOwner), "FOR UPDATE") || strings.Contains(strings.ToUpper(sqlRotateLookupOwner), "FOR SHARE") {
		t.Fatalf("RotateRefreshToken initial owner lookup must remain unlocked to preserve users -> oauth_tokens lock order: %s", sqlRotateLookupOwner)
	}
}
