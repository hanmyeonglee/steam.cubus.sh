package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/models"
)

const (
	rollbackTimeout              = 2 * time.Second
	defaultPoolAcquireTimeout    = 10 * time.Second
	defaultMaxConnLifetime       = 30 * time.Minute
	defaultMaxConnLifetimeJitter = 5 * time.Minute
	defaultMaxConnIdleTime       = 10 * time.Minute
	defaultLockTimeout           = "5s"
	startupMaxAttempts           = 5
	startupMaxBackoff            = 5 * time.Second
)

// RollbackTx rolls back tx using a detached bounded context so client cancellation
// does not abort ROLLBACK and discard an otherwise healthy pooled connection.
func RollbackTx(ctx context.Context, tx pgx.Tx) {
	if tx == nil {
		return
	}
	base := ctx
	if base == nil {
		base = context.Background()
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(base), rollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rollbackCtx)
}

// NewHalfVector validates dimension & finiteness and wraps values as a binary pgvector.HalfVector.
func NewHalfVector(values []float32, expectedDim int) (pgvector.HalfVector, error) {
	if len(values) == 0 {
		return pgvector.HalfVector{}, errors.New("vector must not be empty")
	}
	if expectedDim > 0 && len(values) != expectedDim {
		return pgvector.HalfVector{}, fmt.Errorf("expected vector dimension %d, got %d", expectedDim, len(values))
	}
	for _, v := range values {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return pgvector.HalfVector{}, errors.New("vector contains non-finite value (NaN or Inf)")
		}
	}
	copied := make([]float32, len(values))
	copy(copied, values)
	return pgvector.NewHalfVector(copied), nil
}

// FormatHalfvec validates dimension & finiteness and formats a pgvector halfvec literal.
func FormatHalfvec(values []float32, expectedDim int) (string, error) {
	if len(values) == 0 {
		return "", errors.New("vector must not be empty")
	}
	if expectedDim > 0 && len(values) != expectedDim {
		return "", fmt.Errorf("expected vector dimension %d, got %d", expectedDim, len(values))
	}
	var b strings.Builder
	b.Grow(len(values)*10 + 2)
	b.WriteByte('[')
	for i, v := range values {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return "", errors.New("vector contains non-finite value (NaN or Inf)")
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(fv, 'g', 7, 32))
	}
	b.WriteByte(']')
	return b.String(), nil
}

// RuntimeSettingsPatch holds optional fields for PATCH updates.
type RuntimeSettingsPatch struct {
	CrawlerEnabled    *bool
	StorefrontDelayMS *int
	EmbedderEnabled   *bool
}

// Database wraps a pgxpool.Pool with pgvector registration and settings/metadata helpers.
type Database struct {
	cfg  config.Config
	pool *pgxpool.Pool
}

// Open resolves credentials (DB_BROKER_URL > DATABASE_URL), runs migrations on a bootstrap
// connection before opening the pool (so pgvector types exist), and opens a bounded pgxpool.
func Open(ctx context.Context, cfg config.Config, runMigrations bool) (*Database, error) {
	if cfg.DBPoolMaxConns < 1 || cfg.DBPoolMaxConns > config.MaxAllowedDBPoolSize {
		return nil, fmt.Errorf("DB pool max conns (%d) must be between 1 and %d", cfg.DBPoolMaxConns, config.MaxAllowedDBPoolSize)
	}
	if cfg.DBPoolMinConns < 1 || cfg.DBPoolMinConns > cfg.DBPoolMaxConns {
		return nil, fmt.Errorf("DB pool min conns (%d) must be between 1 and %d", cfg.DBPoolMinConns, cfg.DBPoolMaxConns)
	}

	dsn, err := ResolveDatabaseURL(ctx, cfg.DBBrokerURL, cfg.DatabaseURL, nil)
	if err != nil {
		return nil, err
	}

	return OpenWithDSN(ctx, dsn, cfg, runMigrations)
}

// OpenWithDSN connects using a pre-resolved PostgreSQL DSN.
func OpenWithDSN(ctx context.Context, dsn string, cfg config.Config, runMigrations bool) (*Database, error) {
	if !isPostgresDSN(strings.TrimSpace(dsn)) {
		return nil, errors.New("PostgreSQL DSN must start with postgresql:// or postgres://")
	}
	if cfg.DBPoolMaxConns < 1 || cfg.DBPoolMaxConns > config.MaxAllowedDBPoolSize {
		return nil, fmt.Errorf("DB pool max conns (%d) must be between 1 and %d", cfg.DBPoolMaxConns, config.MaxAllowedDBPoolSize)
	}
	if cfg.DBPoolMinConns < 1 || cfg.DBPoolMinConns > cfg.DBPoolMaxConns {
		return nil, fmt.Errorf("DB pool min conns (%d) must be between 1 and %d", cfg.DBPoolMinConns, cfg.DBPoolMaxConns)
	}

	poolCfg, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection string")
	}
	bootConnCfg := poolCfg.ConnConfig.Copy()
	bootConnCfg.ConnectTimeout = cfg.DBConnectTimeout
	configurePoolConfig(poolCfg, cfg)

	if runMigrations {
		var bootConn *pgx.Conn
		err := retryStartup(ctx, "bootstrap_connect", startupMaxAttempts, sleepContext, func(attemptCtx context.Context) error {
			dialCtx, cancel := context.WithTimeout(attemptCtx, cfg.DBConnectTimeout)
			defer cancel()
			conn, dialErr := pgx.ConnectConfig(dialCtx, bootConnCfg.Copy())
			if dialErr != nil {
				return dialErr
			}
			bootConn = conn
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to connect to PostgreSQL for schema bootstrap (%s)", sanitizePGError(err))
		}
		bootCtx, cancel := context.WithTimeout(ctx, max(cfg.DBConnectTimeout*2, 60*time.Second))
		migErr := RunMigrations(bootCtx, bootConn, cfg)
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		_ = bootConn.Close(closeCtx)
		closeCancel()
		cancel()
		if migErr != nil {
			return nil, migErr
		}
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		slog.Error("failed to open PostgreSQL connection pool", "error_class", sanitizePGError(err))
		return nil, fmt.Errorf("failed to open PostgreSQL connection pool (%s)", sanitizePGError(err))
	}

	if err := retryStartup(ctx, "pool_ping", startupMaxAttempts, sleepContext, func(attemptCtx context.Context) error {
		pingCtx, cancel := context.WithTimeout(attemptCtx, cfg.DBPoolTimeout)
		defer cancel()
		return pool.Ping(pingCtx)
	}); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to ping PostgreSQL connection pool (%s)", sanitizePGError(err))
	}

	return &Database{cfg: cfg, pool: pool}, nil
}

func configurePoolConfig(poolCfg *pgxpool.Config, cfg config.Config) {
	poolCfg.MinConns = cfg.DBPoolMinConns
	poolCfg.MaxConns = cfg.DBPoolMaxConns
	poolCfg.ConnConfig.ConnectTimeout = cfg.DBConnectTimeout
	poolCfg.HealthCheckPeriod = 30 * time.Second
	poolCfg.MaxConnLifetime = defaultMaxConnLifetime
	poolCfg.MaxConnLifetimeJitter = defaultMaxConnLifetimeJitter
	poolCfg.MaxConnIdleTime = defaultMaxConnIdleTime

	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = defaultLockTimeout
	if stmtTimeoutMS := cfg.DBStatementTimeout.Milliseconds(); stmtTimeoutMS > 0 {
		poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = fmt.Sprintf("%dms", stmtTimeoutMS)
	}

	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
			return fmt.Errorf("register pgvector types: %w", err)
		}
		return nil
	}
}

// sanitizePGError classifies a database error without exposing DSNs, credentials, or raw messages.
func sanitizePGError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context_deadline_exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code != "" {
		return "pg_sqlstate_" + pgErr.Code
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op != "" {
		return "net_" + opErr.Op
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "net_dns"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "net_timeout"
		}
		return "net_error"
	}
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return "pg_connect_error"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "connection_eof"
	}
	return fmt.Sprintf("%T", err)
}

func isTransientStartupError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P03", "57P01", "57P02", "53300":
			return true
		}
		return strings.HasPrefix(pgErr.Code, "08")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var connErr *pgconn.ConnectError
	return errors.As(err, &connErr)
}

func retryStartup(
	ctx context.Context,
	opName string,
	maxAttempts int,
	sleepFn func(context.Context, time.Duration) error,
	fn func(context.Context) error,
) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	var lastErr error
	for attempt := range maxAttempts {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		errClass := sanitizePGError(err)
		if ctx.Err() != nil || !isTransientStartupError(err) || attempt == maxAttempts-1 {
			slog.Error("PostgreSQL startup failed",
				"op", opName,
				"attempt", attempt+1,
				"max_attempts", maxAttempts,
				"error_class", errClass,
			)
			return err
		}
		delay := min(time.Duration(500<<attempt)*time.Millisecond, startupMaxBackoff)
		slog.Warn("transient PostgreSQL startup error; retrying",
			"op", opName,
			"attempt", attempt+1,
			"max_attempts", maxAttempts,
			"retry_in", delay,
			"error_class", errClass,
		)
		if sleepErr := sleepFn(ctx, delay); sleepErr != nil {
			return sleepErr
		}
	}
	return lastErr
}

func (d *Database) withPoolTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := d.cfg.DBPoolTimeout
	if timeout <= 0 {
		timeout = defaultPoolAcquireTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// Acquire borrows a pooled connection bounded by DBPoolTimeout.
func (d *Database) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	acqCtx, cancel := d.withPoolTimeout(ctx)
	defer cancel()
	return d.pool.Acquire(acqCtx)
}

// Begin starts a transaction with pool acquire and BEGIN bounded by DBPoolTimeout.
func (d *Database) Begin(ctx context.Context) (pgx.Tx, error) {
	return d.BeginTx(ctx, pgx.TxOptions{})
}

// BeginTx starts a transaction with options, bounding pool acquire and BEGIN by DBPoolTimeout.
func (d *Database) BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error) {
	acqCtx, cancel := d.withPoolTimeout(ctx)
	defer cancel()
	return d.pool.BeginTx(acqCtx, txOptions)
}

// Exec acquires a connection within DBPoolTimeout and executes sql under ctx.
func (d *Database) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c, err := d.Acquire(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer c.Release()
	return c.Exec(ctx, sql, args...)
}

// Query acquires a connection within DBPoolTimeout and runs sql under ctx.
func (d *Database) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c, err := d.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		c.Release()
		return nil, err
	}
	return &connRows{Rows: rows, conn: c}, nil
}

// QueryRow acquires a connection within DBPoolTimeout and queries a single row under ctx.
func (d *Database) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c, err := d.Acquire(ctx)
	if err != nil {
		return errRow{err: err}
	}
	return &connRow{row: c.QueryRow(ctx, sql, args...), conn: c}
}

type errRow struct {
	err error
}

func (e errRow) Scan(...any) error { return e.err }

type connRow struct {
	row  pgx.Row
	conn *pgxpool.Conn
}

func (r *connRow) Scan(dest ...any) error {
	panicked := true
	defer func() {
		if panicked && r.conn != nil {
			r.conn.Release()
			r.conn = nil
		}
	}()
	err := r.row.Scan(dest...)
	panicked = false
	if r.conn != nil {
		r.conn.Release()
		r.conn = nil
	}
	return err
}

type connRows struct {
	pgx.Rows
	conn *pgxpool.Conn
}

func (r *connRows) Close() {
	r.Rows.Close()
	if r.conn != nil {
		r.conn.Release()
		r.conn = nil
	}
}

func (r *connRows) Next() bool {
	if !r.Rows.Next() {
		r.Close()
		return false
	}
	return true
}

func (r *connRows) Scan(dest ...any) error {
	err := r.Rows.Scan(dest...)
	if err != nil {
		r.Close()
	}
	return err
}

func (r *connRows) Values() ([]any, error) {
	vals, err := r.Rows.Values()
	if err != nil {
		r.Close()
	}
	return vals, err
}

// Pool exposes the underlying pgxpool.Pool for internal repository packages.
func (d *Database) Pool() *pgxpool.Pool {
	return d.pool
}

// Close closes the underlying connection pool.
func (d *Database) Close() {
	if d != nil && d.pool != nil {
		d.pool.Close()
	}
}

// Ping verifies database connectivity.
func (d *Database) Ping(ctx context.Context) bool {
	if d == nil || d.pool == nil {
		return false
	}
	var ok int
	err := d.QueryRow(ctx, "SELECT 1").Scan(&ok)
	return err == nil && ok == 1
}

// GetRuntimeSettings reads the singleton runtime_settings row.
func (d *Database) GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error) {
	var rt models.RuntimeSettings
	var updatedAt time.Time
	err := d.QueryRow(ctx,
		`SELECT crawler_enabled, storefront_delay_ms, embedder_enabled, updated_at
		 FROM runtime_settings
		 WHERE id = 1`,
	).Scan(&rt.CrawlerEnabled, &rt.StorefrontDelayMS, &rt.EmbedderEnabled, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.RuntimeSettings{
			CrawlerEnabled:    d.cfg.CrawlerEnabledDefault,
			StorefrontDelayMS: d.cfg.SteamDefaultDelayMS,
			EmbedderEnabled:   d.cfg.EmbedderEnabledDefault,
		}, nil
	}
	if err != nil {
		return models.RuntimeSettings{}, err
	}
	rt.UpdatedAt = &updatedAt
	return rt, nil
}

// UpdateRuntimeSettings partially updates the singleton runtime_settings row.
func (d *Database) UpdateRuntimeSettings(ctx context.Context, patch RuntimeSettingsPatch) (models.RuntimeSettings, error) {
	if patch.StorefrontDelayMS != nil {
		v := *patch.StorefrontDelayMS
		if v < config.MinStorefrontDelayMS || v > config.MaxStorefrontDelayMS {
			return models.RuntimeSettings{}, fmt.Errorf(
				"storefront_delay_ms must be between %d and %d",
				config.MinStorefrontDelayMS,
				config.MaxStorefrontDelayMS,
			)
		}
	}

	var rt models.RuntimeSettings
	var updatedAt time.Time
	err := d.QueryRow(ctx,
		`UPDATE runtime_settings
		 SET crawler_enabled = COALESCE($1, crawler_enabled),
		     storefront_delay_ms = COALESCE($2, storefront_delay_ms),
		     embedder_enabled = COALESCE($3, embedder_enabled),
		     updated_at = NOW()
		 WHERE id = 1
		 RETURNING crawler_enabled, storefront_delay_ms, embedder_enabled, updated_at`,
		patch.CrawlerEnabled,
		patch.StorefrontDelayMS,
		patch.EmbedderEnabled,
	).Scan(&rt.CrawlerEnabled, &rt.StorefrontDelayMS, &rt.EmbedderEnabled, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.RuntimeSettings{}, errors.New("runtime_settings singleton row is missing; run migrations first")
	}
	if err != nil {
		return models.RuntimeSettings{}, err
	}
	rt.UpdatedAt = &updatedAt
	return rt, nil
}

// GetMetadata retrieves a key from crawl_metadata.
func (d *Database) GetMetadata(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := d.QueryRow(ctx, "SELECT value FROM crawl_metadata WHERE key = $1", key).Scan(&val)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetMetadata upserts a key into crawl_metadata.
func (d *Database) SetMetadata(ctx context.Context, key, value string) error {
	_, err := d.Exec(ctx,
		`INSERT INTO crawl_metadata (key, value, updated_at)
		 VALUES ($1, $2, NOW())
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`,
		key, value,
	)
	return err
}

// Record429Event persists last_429_at and increments total_429_count atomically.
func (d *Database) Record429Event(ctx context.Context, occurredAt time.Time) error {
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	tx, err := d.Begin(ctx)
	if err != nil {
		return err
	}
	defer RollbackTx(ctx, tx)

	if _, err := tx.Exec(ctx,
		`INSERT INTO crawl_metadata (key, value, updated_at)
		 VALUES ('last_429_at', $1, NOW())
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`,
		occurredAt.UTC().Format(time.RFC3339Nano),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO crawl_metadata (key, value, updated_at)
		 VALUES ('total_429_count', '1', NOW())
		 ON CONFLICT (key) DO UPDATE
		   SET value = ((COALESCE(NULLIF(crawl_metadata.value, ''), '0')::bigint) + 1)::text,
		       updated_at = NOW()`,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
