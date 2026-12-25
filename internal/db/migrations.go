package db

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"steam.cubus.sh/internal/config"
)

const (
	migrationLockKey   int64 = 839201441
	TextEmbeddingDim         = 1024
	VisualEmbeddingDim       = 768
	AudioEmbeddingDim        = 512
)

// SchemaMigrationsTableDDL creates the lightweight migration history table.
const SchemaMigrationsTableDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version TEXT PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);`

// Migration groups one-time idempotent DDL statements under a unique version key.
type Migration struct {
	Version    string
	Statements []string
}

// ExtensionStatements installs required PostgreSQL extensions.
var ExtensionStatements = []string{
	`CREATE EXTENSION IF NOT EXISTS vector;`,
	`CREATE EXTENSION IF NOT EXISTS pg_trgm;`,
}

// SchemaStatements defines the complete idempotent PostgreSQL + pgvector schema.
var SchemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS titles (
		appid BIGINT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		name_ko TEXT NOT NULL DEFAULT '',
		short_description TEXT NOT NULL DEFAULT '',
		short_description_ko TEXT NOT NULL DEFAULT '',
		about_the_game TEXT NOT NULL DEFAULT '',
		release_date DATE NULL,
		is_early_access BOOLEAN NOT NULL DEFAULT FALSE,
		is_coming_soon BOOLEAN NOT NULL DEFAULT FALSE,
		is_free BOOLEAN NOT NULL DEFAULT FALSE,
		price_cents INTEGER NULL,
		currency TEXT NOT NULL DEFAULT '',
		developers JSONB NOT NULL DEFAULT '[]'::jsonb,
		publishers JSONB NOT NULL DEFAULT '[]'::jsonb,
		genres JSONB NOT NULL DEFAULT '[]'::jsonb,
		categories JSONB NOT NULL DEFAULT '[]'::jsonb,
		supported_languages TEXT NOT NULL DEFAULT '',
		has_korean_ui BOOLEAN NOT NULL DEFAULT FALSE,
		has_korean_subtitles BOOLEAN NOT NULL DEFAULT FALSE,
		has_korean_audio BOOLEAN NOT NULL DEFAULT FALSE,
		metacritic_score INTEGER NULL,
		review_score_desc TEXT NOT NULL DEFAULT '',
		reviews_total INTEGER NOT NULL DEFAULT 0,
		reviews_positive INTEGER NOT NULL DEFAULT 0,
		review_positive_pct INTEGER NULL,
		median_playtime_minutes INTEGER NULL,
		deck_category TEXT NOT NULL DEFAULT 'unknown',
		deck_details_json JSONB NOT NULL DEFAULT '{}'::jsonb,
		header_image_url TEXT NOT NULL DEFAULT '',
		screenshots_json JSONB NOT NULL DEFAULT '[]'::jsonb,
		inline_gifs_json JSONB NOT NULL DEFAULT '[]'::jsonb,
		microtrailer_url TEXT NOT NULL DEFAULT '',
		trailer_hls_url TEXT NOT NULL DEFAULT '',
		last_modified_steam TIMESTAMPTZ NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		fts TSVECTOR NOT NULL DEFAULT ''::tsvector
	);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_fts ON titles USING GIN (fts);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_name_trgm ON titles USING GIN (name gin_trgm_ops);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_name_ko_trgm ON titles USING GIN (name_ko gin_trgm_ops);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_default_sort ON titles (reviews_total DESC, review_positive_pct DESC NULLS LAST, appid ASC);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_release_date ON titles (release_date DESC NULLS LAST);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_price_cents ON titles (price_cents NULLS LAST);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_deck_category ON titles (deck_category);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_korean ON titles (has_korean_subtitles, has_korean_audio);`,
	`CREATE INDEX IF NOT EXISTS idx_titles_median_playtime ON titles (median_playtime_minutes NULLS LAST);`,

	`CREATE TABLE IF NOT EXISTS related_apps (
		appid BIGINT PRIMARY KEY,
		parent_appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		app_type TEXT NOT NULL CHECK (app_type IN ('dlc', 'demo', 'soundtrack')),
		name TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE INDEX IF NOT EXISTS idx_related_apps_parent_type ON related_apps (parent_appid, app_type);`,

	`CREATE TABLE IF NOT EXISTS tags (
		tag_id INTEGER PRIMARY KEY,
		name_en TEXT NOT NULL,
		name_ko TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE INDEX IF NOT EXISTS idx_tags_name_en_lower ON tags (LOWER(name_en));`,
	`CREATE INDEX IF NOT EXISTS idx_tags_name_ko_lower ON tags (LOWER(name_ko));`,

	`CREATE TABLE IF NOT EXISTS title_tags (
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		tag_id INTEGER NOT NULL REFERENCES tags(tag_id) ON DELETE CASCADE,
		weight INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (appid, tag_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_title_tags_tag_appid ON title_tags (tag_id, appid);`,
	`CREATE INDEX IF NOT EXISTS idx_title_tags_appid_weight ON title_tags (appid, weight DESC, tag_id);`,

	`CREATE TABLE IF NOT EXISTS reviews (
		recommendation_id TEXT PRIMARY KEY,
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		language TEXT NOT NULL DEFAULT '',
		voted_up BOOLEAN NOT NULL,
		review_text TEXT NOT NULL DEFAULT '',
		votes_up INTEGER NOT NULL DEFAULT 0,
		playtime_forever_min INTEGER NOT NULL DEFAULT 0,
		playtime_at_review_min INTEGER NOT NULL DEFAULT 0,
		written_during_early_access BOOLEAN NOT NULL DEFAULT FALSE,
		steam_deck BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_reviews_appid_lang_voted ON reviews (appid, language, voted_up, votes_up DESC);`,

	`CREATE TABLE IF NOT EXISTS achievements (
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		api_name TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		global_percent DOUBLE PRECISION NULL,
		PRIMARY KEY (appid, api_name)
	);`,

	`CREATE TABLE IF NOT EXISTS patch_notes (
		gid TEXT PRIMARY KEY,
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		title TEXT NOT NULL DEFAULT '',
		contents_snippet TEXT NOT NULL DEFAULT '',
		published_at TIMESTAMPTZ NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_patch_notes_appid_published ON patch_notes (appid, published_at DESC NULLS LAST);`,

	`CREATE TABLE IF NOT EXISTS similar_titles (
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		similar_appid BIGINT NOT NULL,
		rank INTEGER NOT NULL,
		PRIMARY KEY (appid, similar_appid)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_similar_titles_appid_rank ON similar_titles (appid, rank ASC);`,

	fmt.Sprintf(`CREATE TABLE IF NOT EXISTS title_embeddings_text (
		appid BIGINT PRIMARY KEY REFERENCES titles(appid) ON DELETE CASCADE,
		model_id TEXT NOT NULL DEFAULT '',
		embedding halfvec(%d) NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`, TextEmbeddingDim),
	`CREATE INDEX IF NOT EXISTS idx_title_embeddings_text_hnsw
		ON title_embeddings_text
		USING hnsw (embedding halfvec_cosine_ops);`,

	fmt.Sprintf(`CREATE TABLE IF NOT EXISTS title_embeddings_visual (
		id BIGSERIAL PRIMARY KEY,
		appid BIGINT NOT NULL REFERENCES titles(appid) ON DELETE CASCADE,
		frame_kind TEXT NOT NULL CHECK (frame_kind IN ('screenshot', 'gif', 'microtrailer')),
		frame_url TEXT NOT NULL,
		frame_index INTEGER NOT NULL DEFAULT 0,
		model_id TEXT NOT NULL DEFAULT '',
		embedding halfvec(%d) NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (appid, frame_kind, frame_url, frame_index)
	);`, VisualEmbeddingDim),
	`CREATE INDEX IF NOT EXISTS idx_title_embeddings_visual_hnsw
		ON title_embeddings_visual
		USING hnsw (embedding halfvec_cosine_ops);`,

	fmt.Sprintf(`CREATE TABLE IF NOT EXISTS title_embeddings_audio (
		appid BIGINT PRIMARY KEY REFERENCES titles(appid) ON DELETE CASCADE,
		source_url TEXT NOT NULL DEFAULT '',
		model_id TEXT NOT NULL DEFAULT '',
		embedding halfvec(%d) NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`, AudioEmbeddingDim),
	`CREATE INDEX IF NOT EXISTS idx_title_embeddings_audio_hnsw
		ON title_embeddings_audio
		USING hnsw (embedding halfvec_cosine_ops);`,

	`CREATE TABLE IF NOT EXISTS crawl_state (
		appid BIGINT PRIMARY KEY REFERENCES titles(appid) ON DELETE CASCADE,
		basic_synced_at TIMESTAMPTZ NULL,
		details_synced_at TIMESTAMPTZ NULL,
		reviews_synced_at TIMESTAMPTZ NULL,
		extras_synced_at TIMESTAMPTZ NULL,
		text_embedded_at TIMESTAMPTZ NULL,
		visual_embedded_at TIMESTAMPTZ NULL,
		audio_embedded_at TIMESTAMPTZ NULL,
		next_refresh_at TIMESTAMPTZ NULL,
		consecutive_errors INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_basic_pending ON crawl_state (appid) WHERE basic_synced_at IS NULL;`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_details_pending ON crawl_state (appid) WHERE basic_synced_at IS NOT NULL AND details_synced_at IS NULL;`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_next_refresh ON crawl_state (next_refresh_at ASC NULLS LAST);`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_text_embed_pending ON crawl_state (appid) WHERE details_synced_at IS NOT NULL AND text_embedded_at IS NULL;`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_visual_embed_pending ON crawl_state (appid) WHERE details_synced_at IS NOT NULL AND visual_embedded_at IS NULL;`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_audio_embed_pending ON crawl_state (appid) WHERE details_synced_at IS NOT NULL AND audio_embedded_at IS NULL;`,

	`CREATE TABLE IF NOT EXISTS runtime_settings (
		id SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
		crawler_enabled BOOLEAN NOT NULL DEFAULT TRUE,
		storefront_delay_ms INTEGER NOT NULL DEFAULT 1500 CHECK (storefront_delay_ms >= 500 AND storefront_delay_ms <= 60000),
		embedder_enabled BOOLEAN NOT NULL DEFAULT FALSE,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,
	// Cleanly migrate existing Python-created databases where embedder_device existed.
	`ALTER TABLE runtime_settings DROP COLUMN IF EXISTS embedder_device;`,

	`CREATE TABLE IF NOT EXISTS crawl_metadata (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,

	// Additive OAuth 2.1 Authorization Server & User Management schema (safe on existing DBs).
	`CREATE TABLE IF NOT EXISTS users (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		username TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL,
		status TEXT NOT NULL CHECK (status IN ('pending', 'active', 'denied')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,

	`CREATE TABLE IF NOT EXISTS user_sessions (
		token_hash BYTEA PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		csrf_token TEXT NOT NULL,
		expires_at TIMESTAMPTZ NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,
	`CREATE INDEX IF NOT EXISTS idx_user_sessions_user_id ON user_sessions (user_id);`,
	`CREATE INDEX IF NOT EXISTS idx_user_sessions_expires_at ON user_sessions (expires_at);`,

	`CREATE TABLE IF NOT EXISTS oauth_clients (
		client_id TEXT PRIMARY KEY,
		client_name TEXT NOT NULL,
		redirect_uris JSONB NOT NULL,
		grant_types JSONB NOT NULL,
		response_types JSONB NOT NULL DEFAULT '["code"]'::jsonb,
		token_endpoint_auth_method TEXT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		last_used_at TIMESTAMPTZ NULL
	);`,

	`CREATE TABLE IF NOT EXISTS oauth_auth_codes (
		code_hash BYTEA PRIMARY KEY,
		family_id UUID NOT NULL,
		client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		redirect_uri TEXT NOT NULL,
		scope TEXT NOT NULL,
		resource TEXT NOT NULL,
		code_challenge TEXT NOT NULL,
		code_challenge_method TEXT NOT NULL DEFAULT 'S256',
		expires_at TIMESTAMPTZ NOT NULL,
		used_at TIMESTAMPTZ NULL,
		replayed_at TIMESTAMPTZ NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_auth_codes_expires_at ON oauth_auth_codes (expires_at);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_auth_codes_family_id ON oauth_auth_codes (family_id);`,

	`CREATE TABLE IF NOT EXISTS oauth_tokens (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		family_id UUID NOT NULL,
		access_token_hash BYTEA NOT NULL UNIQUE,
		refresh_token_hash BYTEA UNIQUE,
		client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		scope TEXT NOT NULL,
		resource TEXT NOT NULL,
		access_expires_at TIMESTAMPTZ NOT NULL,
		refresh_expires_at TIMESTAMPTZ NULL,
		rotated_at TIMESTAMPTZ NULL,
		revoked_at TIMESTAMPTZ NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_tokens_user_id ON oauth_tokens (user_id);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_tokens_family_id ON oauth_tokens (family_id);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_tokens_client_id ON oauth_tokens (client_id);`,
}

// IndexTuningStatements drops redundant indexes and adds missing hot-path / reaping indexes.
var IndexTuningStatements = []string{
	`DROP INDEX IF EXISTS idx_titles_reviews_total;`,
	`DROP INDEX IF EXISTS idx_title_embeddings_visual_appid;`,
	`CREATE INDEX IF NOT EXISTS idx_reviews_appid_votes ON reviews (appid, votes_up DESC, created_at DESC NULLS LAST);`,
	`CREATE INDEX IF NOT EXISTS idx_crawl_state_refresh_due ON crawl_state (next_refresh_at ASC, appid ASC) WHERE details_synced_at IS NOT NULL AND next_refresh_at IS NOT NULL;`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_tokens_refresh_exp ON oauth_tokens (refresh_expires_at);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_auth_codes_user_id ON oauth_auth_codes (user_id);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_auth_codes_client_id ON oauth_auth_codes (client_id);`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_clients_reap ON oauth_clients (last_used_at, created_at);`,
}

// Migrations lists versioned one-time migrations applied in order and tracked in schema_migrations.
var Migrations = []Migration{
	{
		Version:    "0001_initial_schema",
		Statements: append(append([]string(nil), ExtensionStatements...), SchemaStatements...),
	},
	{
		Version:    "0002_index_tuning",
		Statements: IndexTuningStatements,
	},
}

type migrationTx interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func applyMigrations(ctx context.Context, tx migrationTx, migrations []Migration) (int, error) {
	if _, err := tx.Exec(ctx, SchemaMigrationsTableDDL); err != nil {
		return 0, fmt.Errorf("create schema_migrations table: %w", err)
	}

	rows, err := tx.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return 0, fmt.Errorf("query applied migrations: %w", err)
	}
	applied := make(map[string]bool, len(migrations))
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan applied migration version: %w", err)
		}
		applied[version] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate applied migrations: %w", err)
	}

	executed := 0
	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		for _, stmt := range m.Statements {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return executed, fmt.Errorf("execute migration %s DDL: %w", m.Version, err)
			}
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING", m.Version); err != nil {
			return executed, fmt.Errorf("record migration %s: %w", m.Version, err)
		}
		applied[m.Version] = true
		executed++
	}
	return executed, nil
}

// RunMigrations applies version-guarded extensions, tables, indexes, and singleton defaults inside a transaction.
func RunMigrations(ctx context.Context, conn *pgx.Conn, cfg config.Config) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer RollbackTx(ctx, tx)

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}

	appliedCount, err := applyMigrations(ctx, tx, Migrations)
	if err != nil {
		return err
	}

	if _, err := tx.Exec(
		ctx,
		`INSERT INTO runtime_settings (id, crawler_enabled, storefront_delay_ms, embedder_enabled)
		 VALUES (1, $1, $2, $3)
		 ON CONFLICT (id) DO NOTHING`,
		cfg.CrawlerEnabledDefault,
		cfg.SteamDefaultDelayMS,
		cfg.EmbedderEnabledDefault,
	); err != nil {
		return fmt.Errorf("seed runtime_settings defaults: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	slog.Info("PostgreSQL + pgvector schema migrations applied cleanly", "applied", appliedCount)
	return nil
}
