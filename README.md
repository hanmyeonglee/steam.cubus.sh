# steam.cubus.sh

Ultra-lightweight **Go 1.27** Steam catalog harvester, 3-channel multimodal discovery engine (Text, Visual, Audio), strict-CSP Web UI, and Streamable HTTP MCP server for `steam.cubus.sh`. All GPU embedding inference is delegated over internal HTTP (`GPU_WORKER_URL`) to `cubus.sh`'s centralized `infra/gpu-worker`.

See [GLOSSARY.md](./GLOSSARY.md) and [docs/adr/](./docs/adr/) for core domain vocabulary and architectural decisions.

## Architecture Overview

- **Single-Store PostgreSQL + `pgvector` (`internal/db/`):** Stores all relational Steam Signals (`titles`, `related_apps`, `tags`, `reviews`, `achievements`, `patch_notes`, `similar_titles`, `crawl_state`, `runtime_settings`), OAuth 2.1 + independent user management tables (`users`, `user_sessions`, `oauth_clients`, `oauth_auth_codes`, `oauth_tokens`), and three `halfvec` HNSW Search Channel tables (`title_embeddings_text` 1024d, `title_embeddings_visual` 768d, `title_embeddings_audio` 512d). Supports `DB_BROKER_URL` (under `cubus.sh`) with fallback to `DATABASE_URL` (standalone local dev) and enforces `pgxpool` max connections `<= 10`.
- **Polite Steam Signal Harvester (`internal/crawler/`):** Token-bucket rate limited with bounded exponential backoff + RFC 9110 `Retry-After` on HTTP `429`/`5xx`, scanning all standalone Steam Titles without a popularity queue (`ORDER BY appid ASC`), extracting inline GIFs from store descriptions, computing median review playtime, and refreshing active games every 14 days (quiet titles every 90 days).
- **Centralized GPU Delegation (`internal/gpuclient/`, `internal/embedder/`):** Delegates `bge-m3` (1024d text), `siglip2` (768d visual frames), and `clap` (512d trailer audio) inference to `GPU_WORKER_URL` using `priority: "high"` for live queries and `priority: "low"` for background batches. When `GPU_WORKER_URL` is unset, degrades gracefully so crawling and FTS/structured filter search continue while vector channels report `gpu_worker_unavailable`.
- **SSRF-Hardened Media Pipeline (`internal/media/`):** Enforces strict HTTPS Steam CDN allowlists (`*.steamstatic.com`, `*.steampowered.com`, `steamcdn-a.akamaihd.net`, `steamstore-a.akamaihd.net`, `steamuserimages-a.akamaihd.net`), custom DNS-pinned public-IP dialing, redirect re-validation, byte caps, `ffmpeg` `-protocol_whitelist file,pipe` + `-format_whitelist`, and immediate cleanup of transient temp directories.
- **MCP OAuth 2.1 Authorization Server & User Management (`internal/auth/`, `internal/web/`, `internal/mcp/`, `internal/admin/`):** Built-in RFC 9728 (`/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp`), RFC 8414 (`/.well-known/oauth-authorization-server`), RFC 7591 Dynamic Client Registration (`/oauth/register`), PKCE `S256` Authorization Code + Refresh Token Rotation with reuse family revocation (`/oauth/authorize`, `/oauth/token`, `/oauth/revoke`), strict-CSP `/signup`, `/login`, `/logout` UI, and `admin.cubus.sh`-compatible user approval/revocation endpoints (`/admin/v1/users`, `/approve`, `/deny`). `/mcp` accepts OAuth 2.1 access tokens (with optional `MCP_BEARER_TOKEN` static fallback) and returns `401` with RFC 9728 `WWW-Authenticate` metadata when unauthenticated. Public read-only catalog Web UI (`/`, `/api/v1/*`, `/healthz`) remains open.

## Environment Variables (`.env`)

Copy `.env.example` to `.env` before running:

| Key | Required | Default | Description |
| --- | --- | --- | --- |
| `STEAM_WEB_API_KEY` | Yes (for full crawling) | `""` | Steam Web API key for `IStoreService` & `ISteamUserStats`. |
| `PUBLIC_BASE_URL` | Recommended | `http://127.0.0.1:8000` | Public origin for OAuth 2.1 metadata, RFC 8707 resource binding, and `Secure` session cookies (`https://steam.cubus.sh` in prod). |
| `MCP_BEARER_TOKEN` | Optional | `""` | Optional static Bearer token fallback for `/mcp` alongside OAuth 2.1 (`>= 16` ASCII bytes if set). |
| `ADMIN_API_TOKEN` | Optional | `""` | Optional Bearer token for the internal `:9090` admin listener. |
| `DATABASE_URL` | Local standalone only | — | PostgreSQL DSN used when `DB_BROKER_URL` is unset (injected by `cubus.sh` in prod). |
| `GPU_WORKER_URL` | Injected by `cubus.sh` | `""` | Internal URL for `infra/gpu-worker` (e.g. `http://gpu-worker:8080`). |
| `TEXT_MODEL_ID` | No | `bge-m3` | Text embedding model ID on `gpu-worker` (1024d). |
| `VISUAL_MODEL_ID` | No | `siglip2` | Visual embedding model ID on `gpu-worker` (768d). |
| `AUDIO_MODEL_ID` | No | `clap` | Audio embedding model ID on `gpu-worker` (512d). |
| `EMBEDDER_TEXT_BATCH_SIZE` | No | `32` | Background text batch size (1–64). |
| `EMBEDDER_VISUAL_BATCH_SIZE` | No | `8` | Background visual title batch size (1–32). |
| `EMBEDDER_AUDIO_BATCH_SIZE` | No | `8` | Background audio title batch size (1–16). |
| `STEAM_DEFAULT_DELAY_MS` | No | `1500` | Default minimum delay between storefront requests (500–60000 ms). |
| `STEAM_MAX_BACKOFF_SECONDS` | No | `300` | Upper bound for HTTP `429`/`5xx` exponential backoff. |
| `STEAM_USER_AGENT` | No | `steam.cubus.sh/0.1 (+https://steam.cubus.sh)` | Polite HTTP User-Agent header. |
| `DB_POOL_MIN_SIZE` | No | `1` | Minimum `pgxpool` connections. |
| `DB_POOL_MAX_SIZE` | No | `8` | Maximum `pgxpool` connections (strictly `<= 10` for `db-broker` `CONNECTION LIMIT 15`). |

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
