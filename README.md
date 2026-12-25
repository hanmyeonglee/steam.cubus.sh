<p align="left">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="internal/web/static/icons/icon-dark-128.png">
    <source media="(prefers-color-scheme: light)" srcset="internal/web/static/icons/icon-light-128.png">
    <img alt="STEAMCP logo" src="internal/web/static/icons/icon-dark-128.png" width="56" height="56">
  </picture>
</p>

# STEAMCP (`steam.cubus.sh`)

> Read-only Model Context Protocol (MCP) server for multimodal Steam catalog discovery over Streamable HTTP.

STEAMCP lets AI agents search Steam titles by semantic meaning, screenshot aesthetics, and trailer audio — combined with structured filters (tags, reviews, playtime, price, Korean localization, Steam Deck status) — without scraping store pages. It runs publicly at [steam.cubus.sh](https://steam.cubus.sh) and is packaged as a single Go binary with PostgreSQL + `pgvector` for self-hosting.

- **Connecting an MCP client?** Jump to [Quick Start (MCP Client)](#quick-start-mcp-client) to connect to `https://steam.cubus.sh/mcp` in 10 seconds.
- **Self-hosting or contributing?** Jump to [Self-Hosting & Local Development](#self-hosting--local-development).

## Contents

- [Quick Start (MCP Client)](#quick-start-mcp-client)
- [MCP Tools & Rate Budget](#mcp-tools--rate-budget)
- [Self-Hosting & Local Development](#self-hosting--local-development)
- [Architecture & Security Boundaries](#architecture--security-boundaries)
- [Known Limitations & When Not to Use](#known-limitations--when-not-to-use)
- [Status, Contributing, Security & License](#status-contributing-security--license)

## Quick Start (MCP Client)

Add `steamcp` to your MCP client configuration (e.g., `mcp.json`):

```json
{
  "mcpServers": {
    "steamcp": {
      "type": "http",
      "url": "https://steam.cubus.sh/mcp"
    }
  }
}
```

Verify connectivity directly with `curl` (Streamable HTTP, stateless JSON-RPC 2.0 `POST`):

```sh
curl -sS https://steam.cubus.sh/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Example response (truncated):

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "tools": [
      { "name": "search_titles", "description": "Hybrid 3-channel (Text, Visual, Audio) + FTS + structured filter search across Steam Titles." },
      { "name": "find_similar_titles", "description": "Find Steam Titles similar to a seed AppID or Title name across Search Channels and Valve's graph." }
    ]
  }
}
```

Transport notes: `POST /mcp` negotiates MCP `2026-07-28`, `2025-11-25`, `2025-06-18`, and `2025-03-26` (supporting both `initialize` and stateless `server/discover`, `MCP-Protocol-Version` headers, `structuredContent`/`outputSchema`, read-only tool annotations, and `1 MiB` max body). `GET /mcp` SSE streams are disabled (`405`), and `DELETE /mcp` returns `204`. The server also ships the bundled **`steamcp-discovery`** Agent Skill via **SEP-2640 (`io.modelcontextprotocol/skills`)** (`skills/list`, `skills/get`, `resources/list`, `resources/read` over `skill://steamcp-discovery/SKILL.md`). Machine-readable discovery documents are served at [`/llms.txt`](https://steam.cubus.sh/llms.txt), [`/llms-full.txt`](https://steam.cubus.sh/llms-full.txt), and [`/.well-known/mcp/server-card.json`](https://steam.cubus.sh/.well-known/mcp/server-card.json) (SEP-2127).

### Optional: Personal Steam Library & Wishlist (Local Companion)

STEAMCP intentionally does not accept personal `STEAM_API_KEY` credentials on the public server. If you also want your agent to read your owned games, playtime, achievements, and wishlist, pair STEAMCP with an independent third-party local `stdio` MCP server such as [`Grinv/steam-games-mcp`](https://github.com/Grinv/steam-games-mcp) (MIT license, Node.js `>= 22.18`):

```json
{
  "mcpServers": {
    "steamcp": {
      "type": "http",
      "url": "https://steam.cubus.sh/mcp"
    },
    "steam-games": {
      "command": "npx",
      "args": ["-y", "steam-games-mcp"],
      "env": {
        "STEAM_API_KEY": "YOUR_STEAM_WEB_API_KEY",
        "STEAM_ID": "YOUR_STEAMID64"
      }
    }
  }
}
```

> `steam-games-mcp` is an independent third-party open-source project not maintained by STEAMCP. Running it locally via `stdio` keeps your Steam Web API key on your own machine (communicating directly with `api.steampowered.com`).

## MCP Tools & Rate Budget

All five tools are strictly read-only:

| Tool | Cost | Timeout | Purpose |
| --- | ---: | ---: | --- |
| `search_titles` | `5` | `25s` | Hybrid FTS + 3-channel vector (`text_query`, `visual_query`, `audio_query`) + structured filters (`tags`, price, playtime, reviews, dates, Korean support, Steam Deck, demo/OST). |
| `find_similar_titles` | `2` | `25s` | Find lookalikes for a seed AppID or title across `text`/`visual`/`audio` channels plus Valve's related-app graph (`include_valve_graph`). |
| `get_title_details` | `1` | `10s` | Full signals for one AppID: metadata, tags, EN/KO/negative reviews, achievements, and patch notes. |
| `inspect_title_visuals` | `1` | `10s` | Up to `6` (default `4`) verified Steam CDN screenshot/GIF/header URLs and store link (URL-only, no base64 payloads). |
| `get_catalog_stats` | `1` | `10s` | Redacted catalog coverage counts and crawler/embedder status. |

**Rate budget & concurrency:** `/mcp` uses a single **global cost-based token bucket** shared across all callers (no per-IP MCP limit) with default refill `120` tokens/sec and burst `240` tokens, plus a hard cap of `32` concurrent in-flight requests (`503` with `Retry-After: 1` when busy). Protocol methods (`initialize`, `ping`, `tools/list`) cost `1` token; batches charge their total cost upfront. Exhausted budget returns HTTP `429` (`-32029`) with `Retry-After`. Live budget utilization is exposed at [`GET /api/v1/health`](https://steam.cubus.sh/api/v1/health).

**Recommended agent workflow:**
1. When a reference title is known, start with `find_similar_titles` (`channels: ["text", "visual", "audio"]`, `include_valve_graph: true`).
2. Otherwise call `search_titles` with `text_query` + structured filters; add `visual_query` for art style/atmosphere, and add `audio_query` **only** when music or sound mood is explicitly requested (omit it for purely mechanical queries to avoid genre drift).
3. Verify top candidates with `get_title_details` and `inspect_title_visuals` before recommending.

## Self-Hosting & Local Development

### Prerequisites

| Dependency | Version | Why it is needed |
| --- | --- | --- |
| **Docker + Compose v2** | Current | Builds the runtime container and launches the standalone `postgres` + `steam` stack ([`docker-compose.yml`](docker-compose.yml)). |
| **PostgreSQL + `pgvector`** | PG `18` / `pgvector 0.8.7+` | Single store for catalog tables, FTS/trigram search, and 3 `halfvec` HNSW indexes (`1024d` text, `768d` visual, `512d` audio); bundled by `docker-compose.yml`. |
| **Go** | `1.27.5+` | Required only for native builds, `go vet`, and `go test -race` outside Docker ([`go.mod`](go.mod)). |
| **Steam Web API key** | Optional | Enables `IStoreService` tag/AppID discovery and `ISteamUserStats` achievement schemas during crawling. |
| **`gpu-worker` HTTP service** | Optional | External inference server (`bge-m3`, `siglip2`, `clap`) for dense vector queries and background embedding. |
| **`ffmpeg`** | Optional (in container) | Decodes trailer audio and animated media for visual/audio embeddings; preinstalled in [`Dockerfile`](Dockerfile). |

### Standalone Docker

```sh
cp .env.example .env
docker compose up --build -d
```

The standalone stack binds the public portal and `/mcp` to `http://127.0.0.1:8000` with a local `pgvector/pgvector:0.8.7-pg18-bookworm` container.

> **Parent `cubus.sh` integration:** This repository defines its service contract in [`compose.service.yml`](compose.service.yml), consumed via Compose `extends` by the parent `cubus.sh` stack (which injects `DB_BROKER_URL`, `GPU_WORKER_URL`, `ADMIN_BIND_CIDR`, and `ADMIN_ALLOW_CIDR`). See the parent `cubus.sh` repository for production deployment.

### Key Configuration & Graceful Degradation

Copy [`.env.example`](.env.example) to `.env`. Full tuning variables (`MCP_GLOBAL_RATE_PER_SEC`, `DB_POOL_MAX_SIZE`, model IDs, crawler/embedder batch sizes) and defaults live in [`internal/config/config.go`](internal/config/config.go).

| Variable | Code Default | Purpose |
| --- | --- | --- |
| `STEAM_WEB_API_KEY` | `""` | Steam Web API key (`IStoreService` & `ISteamUserStats`). |
| `PUBLIC_BASE_URL` | `http://127.0.0.1:8000` | Bare public origin for MCP `serverInfo.icons`/metadata and OAuth 2.1 (`https://steam.cubus.sh` in prod). |
| `MCP_ALLOW_ANONYMOUS` | `false` (`true` in `.env.example`) | When `true`, serves public read-only `/mcp` and disables `/login`, `/signup`, `/oauth/*`, and admin user routes. |
| `MCP_BEARER_TOKEN` | `""` | Optional static Bearer token (`>= 16` printable ASCII bytes) when `MCP_ALLOW_ANONYMOUS=false`. |
| `DATABASE_URL` | `""` | Standalone PostgreSQL DSN (used when `DB_BROKER_URL` is unset). |
| `GPU_WORKER_URL` | `""` | Internal URL for centralized `gpu-worker` (e.g., `http://gpu-worker:8080`). |
| `ADMIN_API_TOKEN` | `""` | Bearer token (`>= 16` ASCII bytes) for the optional internal `:9090` Admin API. |

**Graceful degradation:**
- **`GPU_WORKER_URL` unset or unreachable:** The server boots normally; `GET /api/v1/health` reports `components.gpu_worker` as `"disabled"` (unset) or `"degraded"` (unreachable). `search_titles` falls back to PostgreSQL FTS + structured filters with `"gpu_worker_unavailable"` in `warnings`, and `find_similar_titles` continues using Valve's related-app graph and any stored embeddings.
- **`STEAM_WEB_API_KEY` unset:** The server boots normally and serves existing catalog data and Storefront enrichment, but skips tag sync, `IStoreService` AppID discovery, and `ISteamUserStats` achievement schemas.

### Local Build & Tests

```sh
go vet ./...
go test -race ./...
```

## Architecture & Security Boundaries

**Listeners & endpoints:**
- **Public HTTP (`:8000`, `internal/web`, `internal/mcp`):** Status portal (`/`), Streamable HTTP MCP (`/mcp`), health and telemetry (`/healthz`, `/api/v1/health`, `/api/v1/stats`), web/AI discovery (`/llms.txt`, `/llms-full.txt`, `/.well-known/mcp/server-card.json`, `/.well-known/security.txt`, `/robots.txt`, `/sitemap.xml`), and optional OAuth 2.1 / auth UI routes when `MCP_ALLOW_ANONYMOUS=false`.
- **Internal Admin API (`:9090`, `internal/admin`):** Disabled unless `ADMIN_BIND_CIDR` is explicitly set. Resolves and binds strictly to the matching interface IP (never `0.0.0.0`), enforces peer allowlisting via `ADMIN_ALLOW_CIDR`, and caps concurrent connections at `16`.

**Security posture:**
- **Container hardening ([`compose.service.yml`](compose.service.yml), [`Dockerfile`](Dockerfile)):** Non-root user (`10001:10001`), `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, `noexec,nosuid,nodev` `/tmp` `tmpfs`, `mem_limit: 1g`, `GOMEMLIMIT=768MiB`, and `pids_limit: 128`.
- **Fail-closed auth & secret hygiene:** With `MCP_ALLOW_ANONYMOUS=false`, `/mcp` requires OAuth 2.1 (`steam:read`) or a validated `MCP_BEARER_TOKEN` and rejects non-loopback `http://` `PUBLIC_BASE_URL` values. Sensitive env vars (`STEAM_WEB_API_KEY`, `ADMIN_API_TOKEN`, `MCP_BEARER_TOKEN`, `DATABASE_URL`) are unset from the process environment immediately after startup load.
- **SSRF-hardened media pipeline ([`internal/media/media.go`](internal/media/media.go)):** Fetches only allowlisted Steam CDN hosts (`.steamstatic.com`, `.steampowered.com`, `steamcdn-a.akamaihd.net`, `steamstore-a.akamaihd.net`, `steamuserimages-a.akamaihd.net`), blocks private/loopback/link-local/CGNAT/reserved IP ranges, caps redirects (`3`), image decode size (`25 MP`), and downloads (`25 MiB` default), and enforces strict `ffmpeg` format/codec allowlists.
- **Web hardening:** Strict CSP (`default-src 'self'`, `frame-ancestors 'none'`), `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, and LRU-bounded per-IP rate limiting (`120 req/min` default) on non-MCP endpoints.

## Known Limitations & When Not to Use

- **Shared public budget, no SLA:** `https://steam.cubus.sh/mcp` is a best-effort public instance sharing a single `120 tok/s` (`240` burst) budget and `32` in-flight cap across all users. Do not rely on it for bulk scraping or SLA-critical workloads — self-host instead.
- **No bundled ML inference:** Dense text/visual/audio search and background embedding require an external `gpu-worker` service (`GPU_WORKER_URL`); without it, search is limited to PostgreSQL FTS and structured filters.
- **Catalog freshness & daily batch window:** The polite crawler refreshes active titles every `14` days and quiet titles every `90` days by default; new embeddings run once daily at **`00:00 UTC`** with exclusive top GPU priority while `/mcp` briefly returns HTTP `503` (`Retry-After: 60`) maintenance until the batch finishes. Live flash-sale pricing, real-time concurrent player counts, and personal Steam library/account queries are out of scope.
- **In-container `ffmpeg` decoding:** Background visual/audio embedding invokes `ffmpeg` inside the container (constrained by allowlists, timeouts, and a read-only root filesystem). `ffmpeg` is unused when running FTS-only or querying a pre-indexed database.

## Status, Contributing, Security & License

- **Status:** Active — deployed at [https://steam.cubus.sh](https://steam.cubus.sh).
- **Contributing:** Bug reports and pull requests are welcome at [github.com/hanmyeonglee/steam.cubus.sh](https://github.com/hanmyeonglee/steam.cubus.sh). Run `go vet ./...` and `go test -race ./...` before submitting, keep [`compose.service.yml`](compose.service.yml) free of host-specific wiring, and discuss schema or dependency changes in an issue first.
- **Security:** Report vulnerabilities privately via [GitHub Security Advisories](https://github.com/hanmyeonglee/steam.cubus.sh/security/advisories/new) (also listed at [`/.well-known/security.txt`](https://steam.cubus.sh/.well-known/security.txt)). Please do not file public issues for security vulnerabilities.
- **License:** No `LICENSE` file is currently included in this repository. All rights are reserved by the author unless an explicit license is added.
