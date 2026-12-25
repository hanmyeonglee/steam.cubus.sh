# steam.cubus.sh

Ultra-lightweight **Go 1.27** Steam catalog harvester, 3-channel multimodal discovery engine (Text, Visual, Audio), live health portal, and Streamable HTTP MCP server for `steam.cubus.sh`. All GPU embedding inference is delegated over internal HTTP (`GPU_WORKER_URL`) to `cubus.sh`'s centralized `infra/gpu-worker`.

## Architecture Overview

- **Single-Store PostgreSQL + `pgvector` (`internal/db/`):** Stores relational Steam catalog data (`titles`, `related_apps`, `tags`, `reviews`, `achievements`, `patch_notes`, `similar_titles`, `crawl_state`, `runtime_settings`), optional OAuth 2.1/user tables, and three `halfvec` HNSW embedding tables (`title_embeddings_text` 1024d, `title_embeddings_visual` 768d, `title_embeddings_audio` 512d). Supports `DB_BROKER_URL` (under `cubus.sh`) with fallback to `DATABASE_URL` (standalone local dev) and enforces `pgxpool` max connections `<= 20`.
- **Polite Steam Harvester (`internal/crawler/`):** Token-bucket rate-limited crawler with bounded exponential backoff + RFC 9110 `Retry-After` on HTTP `429`/`5xx`, extracting inline GIFs, computing median review playtime, and refreshing active games every 14 days (quiet titles every 90 days).
- **Centralized GPU Delegation (`internal/gpuclient/`, `internal/embedder/`):** Delegates `bge-m3` (1024d text), `siglip2` (768d visual frames), and `clap` (512d trailer audio) inference to `GPU_WORKER_URL` (`priority: "high"` for live queries, `"low"` for background batches). Degrades cleanly to FTS/structured filter search when `GPU_WORKER_URL` is unset or unreachable.
- **Hybrid Search Engine (`internal/search/`):** Combines PostgreSQL FTS/trigram + 3-channel `halfvec` search with Reciprocal Rank Fusion (RRF), selective-filter exact-scan branching (`<= 4,000` filtered titles), `NOT MATERIALIZED` broad-filter HNSW scans, and a 4,096-entry LRU+singleflight query vector cache.
- **Streamable HTTP MCP & Public Health Portal (`internal/mcp/`, `internal/web/`, `internal/admin/`):**
  - Exposes 5 read-only MCP tools (`search_titles`, `find_similar_titles`, `get_title_details`, `inspect_title_visuals` [URL-only], `get_catalog_stats`) over `POST /mcp` (`2025-03-26`) with `serverInfo.icons` and a **global cost-based token-bucket rate limiter** (no per-IP MCP limit).
  - Supports public anonymous access (`MCP_ALLOW_ANONYMOUS=true`, disabling `/login`, `/signup`, `/oauth/*`, and Admin user routes) or fail-closed OAuth 2.1 + static Bearer authentication (`MCP_ALLOW_ANONYMOUS=false`).
  - Serves a strict-CSP minimal status portal on `/`, `/healthz`, `/api/v1/health`, `/api/v1/stats`, and an internal `:9090` Admin API (`internal/admin/`) for `admin.cubus.sh`.

## Environment Variables (`.env`)

Copy `.env.example` to `.env` before running. Only the core variables below need to be configured; optional tuning knobs use safe defaults in `internal/config/config.go`.

| Key | Required | Default | Description |
| --- | --- | --- | --- |
| `STEAM_WEB_API_KEY` | Yes (for full crawling) | `""` | Steam Web API key for `IStoreService` & `ISteamUserStats`. |
| `PUBLIC_BASE_URL` | Recommended | `http://127.0.0.1:8000` | Public origin for MCP `serverInfo.icons`/`websiteUrl` and OAuth 2.1 metadata (`https://steam.cubus.sh` in prod). |
| `MCP_ALLOW_ANONYMOUS` | No | `false` | Set `true` for public unauthenticated `/mcp` (disables `/login`, `/signup`, `/oauth/*`, and Admin user endpoints). |
| `MCP_BEARER_TOKEN` | Optional | `""` | Static Bearer token fallback when `MCP_ALLOW_ANONYMOUS=false` (`>= 16` ASCII bytes). |
| `ADMIN_API_TOKEN` | Optional | `""` | Bearer token for the internal `:9090` Admin API listener. |
| `DATABASE_URL` | Local standalone only | — | PostgreSQL DSN used when `DB_BROKER_URL` is unset (injected by `cubus.sh` in prod). |
| `GPU_WORKER_URL` | Injected by `cubus.sh` | `""` | Internal URL for `infra/gpu-worker` (e.g. `http://gpu-worker:8080`). |

Optional tuning overrides (code defaults used when unset): `MCP_GLOBAL_RATE_PER_SEC` (`120`), `MCP_GLOBAL_BURST` (`240`), `DB_POOL_MIN_SIZE` (`4`), `DB_POOL_MAX_SIZE` (`16`, max `20`), `TEXT_MODEL_ID` (`bge-m3`), `VISUAL_MODEL_ID` (`siglip2`), `AUDIO_MODEL_ID` (`clap`), `EMBEDDER_TEXT_BATCH_SIZE` (`32`), `EMBEDDER_VISUAL_BATCH_SIZE` (`8`), `EMBEDDER_AUDIO_BATCH_SIZE` (`8`), `STEAM_DEFAULT_DELAY_MS` (`1500`), `STEAM_MAX_BACKOFF_SECONDS` (`300`), `STEAM_USER_AGENT`.

## Local Development & Tests

```sh
go vet ./...
go test -race ./...
```

To run the standalone local stack (Go service + local `pgvector` PostgreSQL on `127.0.0.1:8000`):

```sh
cp .env.example .env
docker compose up --build
```
