# Cooperative GPU Lease Boundary (Deferring Shared `gpu-broker`)

---
status: accepted
---

We will isolate all GPU model loading, inference, and explicit VRAM unloading in `steam.cubus.sh` behind a `GpuLease` interface (initially backed by a local in-process lease) rather than building `cubus.sh`'s shared `infra/gpu-broker` up front.

## Considered Options

- **Build `infra/gpu-broker` First**: Solves 3 GiB GTX 1060 contention between `choice` and `steam` immediately, but delays delivering `steam.cubus.sh`.
- **CPU-Only `steam` Indexing**: Avoids GPU contention entirely, but makes 150k-title multimodal image/audio encoding significantly slower on 4 CPU cores.
- **Deferred `gpu-broker` via `GpuLease` Boundary (Chosen)**: Keeps `steam.cubus.sh` deliverable first while guaranteeing that every GPU batch step can cleanly yield and unload VRAM when `infra/gpu-broker` is introduced next.

## Consequences

- Until `infra/gpu-broker` is deployed, `steam`'s GPU batch embedder must be operated carefully (e.g., toggleable via `admin.cubus.sh` or CPU-safe mode) whenever `choice` is actively serving GPU traffic on `driftwood`.
- All three local encoders must support explicit load/unload lifecycle hooks under `GpuLease`.
