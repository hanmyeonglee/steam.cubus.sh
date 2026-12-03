package db

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"steam.cubus.sh/internal/config"
)

const (
	migrationLockKey   int64 = 839201441
	TextEmbeddingDim         = 1024
	VisualEmbeddingDim       = 768
	AudioEmbeddingDim        = 512
)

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
	`CREATE INDEX IF NOT EXISTS idx_titles_reviews_total ON titles (reviews_total DESC, appid ASC);`,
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
	`CREATE INDEX IF NOT EXISTS idx_title_embeddings_visual_appid ON title_embeddings_visual (appid);`,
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
}

// RunMigrations applies idempotent extensions, tables, indexes, and singleton defaults inside a transaction.
func RunMigrations(ctx context.Context, conn *pgx.Conn, cfg config.Config) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	for _, stmt := range ExtensionStatements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("execute extension DDL: %w", err)
		}
	}
	for _, stmt := range SchemaStatements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("execute schema DDL: %w", err)
		}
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
	slog.Info("PostgreSQL + pgvector schema migrations applied cleanly")
	return nil
}
