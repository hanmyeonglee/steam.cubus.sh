package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvec "github.com/pgvector/pgvector-go/pgx"

	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/models"
)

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
	poolCfg.MinConns = cfg.DBPoolMinConns
	poolCfg.MaxConns = cfg.DBPoolMaxConns
	poolCfg.ConnConfig.ConnectTimeout = cfg.DBConnectTimeout
	poolCfg.HealthCheckPeriod = 30 * time.Second

	if runMigrations {
		bootCtx, cancel := context.WithTimeout(ctx, max(cfg.DBConnectTimeout*2, 15*time.Second))
		bootConn, err := pgx.ConnectConfig(bootCtx, poolCfg.ConnConfig.Copy())
		if err != nil {
			cancel()
			return nil, errors.New("failed to connect to PostgreSQL for schema bootstrap")
		}
		migErr := RunMigrations(bootCtx, bootConn, cfg)
		_ = bootConn.Close(bootCtx)
		cancel()
		if migErr != nil {
			return nil, migErr
		}
	}

	stmtTimeoutMS := cfg.DBStatementTimeout.Milliseconds()
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
			return fmt.Errorf("register pgvector types: %w", err)
		}
		if stmtTimeoutMS > 0 {
			if _, err := conn.Exec(ctx, "SELECT set_config('statement_timeout', $1, false)", fmt.Sprintf("%dms", stmtTimeoutMS)); err != nil {
				return fmt.Errorf("set statement_timeout: %w", err)
			}
		}
		return nil
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, errors.New("failed to open PostgreSQL connection pool")
	}

	pingCtx, cancel := context.WithTimeout(ctx, cfg.DBPoolTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, errors.New("failed to ping PostgreSQL connection pool")
	}

	return &Database{cfg: cfg, pool: pool}, nil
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
	err := d.pool.QueryRow(ctx, "SELECT 1").Scan(&ok)
	return err == nil && ok == 1
}

// GetRuntimeSettings reads the singleton runtime_settings row.
func (d *Database) GetRuntimeSettings(ctx context.Context) (models.RuntimeSettings, error) {
	var rt models.RuntimeSettings
	var updatedAt time.Time
	err := d.pool.QueryRow(ctx,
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
	err := d.pool.QueryRow(ctx,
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
	err := d.pool.QueryRow(ctx, "SELECT value FROM crawl_metadata WHERE key = $1", key).Scan(&val)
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
	_, err := d.pool.Exec(ctx,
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
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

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
