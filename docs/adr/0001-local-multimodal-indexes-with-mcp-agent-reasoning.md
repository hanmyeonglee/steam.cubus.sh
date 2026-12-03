# Local Multimodal Indexes with MCP Agent Reasoning

---
status: accepted
---

We will run three independent local embedding encoders (multilingual text, image-text via SigLIP 2, and audio-text via CLAP) on `driftwood` with zero external AI API dependencies, fusing per-channel rankings via Reciprocal Rank Fusion (RRF), and delegate abstract query decomposition and final visual reranking to the MCP client agent.

## Considered Options

- **External Multimodal VLM / Embedding API**: Highest raw quality for abstract captions, but rejected because ongoing paid API plans are a non-goal.
- **Local 3B VLM Captioning on Server**: Zero API cost, but `driftwood`'s GTX 1060 3GB VRAM (shared with `playlist`) makes full-catalog VLM captioning impractically slow and risks VRAM contention.
- **Local 3-Channel Encoders + MCP Agent Delegation (Chosen)**: Each lightweight encoder fits within 3GB VRAM (run sequentially during batch indexing), keeps recurring AI cost at zero, and leverages the already-capable MCP client agent for abstract query expansion and visual verification of top candidates.

## Consequences

- Querying on the public Web UI uses direct hybrid retrieval (text + visual + structured filters) without server-side LLM expansion.
- Because the three encoders occupy incompatible vector spaces, each channel must be stored and queried in its own index and combined only at the ranking layer.
- Changing an embedding model later requires re-indexing that channel across the catalog.
