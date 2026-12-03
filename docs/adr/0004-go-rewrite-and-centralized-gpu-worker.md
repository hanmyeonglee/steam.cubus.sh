# Go 1.27 Service Rewrite and Centralized `gpu-worker` Delegation

---
status: accepted
supersedes: 0003-cooperative-gpu-lease-boundary.md
---

We will run `steam.cubus.sh` as a lightweight **Go 1.27** binary (`debian:bookworm-slim` + `ca-certificates` + `ffmpeg`, zero Python/PyTorch/CUDA in the app container) and delegate all 3-channel multimodal embedding inference (`bge-m3`, `siglip2`, `clap`) over `cubus.sh`'s internal `gpu` network to the centralized `infra/gpu-worker` service (`GPU_WORKER_URL`), superseding the in-process `GpuLease` boundary from ADR 0003.

## Consequences

- `steam` no longer requires NVIDIA runtime access, GPU reservations in `compose.service.yml`, or a `steam-models` model cache volume.
- `embedder_device` is retired from `steam`'s `runtime_settings` table and internal Admin API; GPU scheduling and device selection are owned centrally by `infra/gpu-worker`.
- Live search queries submit with `priority: "high"` while background batch indexing submits with `priority: "low"`; when `GPU_WORKER_URL` is unset or unreachable, crawling and FTS/structured filter search degrade gracefully while vector channels report `gpu_worker_unavailable`.
