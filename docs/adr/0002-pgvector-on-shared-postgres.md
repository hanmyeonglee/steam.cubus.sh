# Single-Store PostgreSQL with pgvector on Shared Postgres

---
status: accepted
---

We will enable `pgvector` on `cubus.sh`'s shared `postgres` image (keeping the base `postgres:18.7-alpine3.24` patch version pinned) so `steam.cubus.sh` stores all relational metadata, reviews, crawl state, full-text search indexes, and all three `Search Channel` vector indexes (using `halfvec` HNSW indexes) inside its single `db-broker`-provisioned PostgreSQL database (`svc_steam`).

## Considered Options

- **Shared Postgres + Embedded LanceDB**: Avoids touching root `cubus.sh`'s `postgres` image and keeps vectors disk-backed, but introduces dual-store synchronization and split filtering logic.
- **Shared Postgres + Qdrant Sidecar**: Adds an extra always-on container and breaks the single-service `compose.service.yml` pattern for a modest (~10–15 GB) dataset.
- **Shared Postgres with `pgvector` (Chosen)**: Eliminates dual-store sync entirely, enables single-SQL hybrid filtering + vector search, and fits comfortably within `driftwood`'s 15 GiB RAM when vectors are stored as `halfvec` (~3–5 GB total vector footprint).

## Consequences

- Root `cubus.sh` requires a small pinned Dockerfile (similar to `config/nginx-proxy.Dockerfile`) or official pinned `pgvector` image matching `postgres:18.7-alpine3.24`, and `db-broker` (or superuser bootstrap) must allow `CREATE EXTENSION IF NOT EXISTS vector` in `svc_steam`.
- Any future `cubus.sh` service that wants vector search can also reuse `pgvector` without extra sidecars.
