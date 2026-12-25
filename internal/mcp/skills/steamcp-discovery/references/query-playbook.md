# STEAMCP Query & Budget Playbook

## Tool Cost Budget

`/mcp` shares a global token bucket across all callers (`120 tok/s` refill, `240` burst, `32` in-flight cap):

| Tool | Cost | Typical Use per User Turn |
| --- | ---: | --- |
| `search_titles` | `5` | 1–3 complementary queries |
| `find_similar_titles` | `2` | 1–2 seed lookups |
| `get_title_details` | `1` | 3–5 finalists |
| `inspect_title_visuals` | `1` | 3–5 finalists |
| `get_catalog_stats` | `1` | Only when checking catalog coverage/status |

Keep a single recommendation turn lean (roughly 15–25 tokens total). Avoid blind pagination loops.

## Writing Effective Queries

- **`text_query` (BGE-M3 + PostgreSQL FTS):** Combine concrete gameplay mechanics, loop verbs, and subgenre terms (e.g., `"turn-based roguelike deckbuilder grid tactics"` or `"협동 생존 크래프팅 기지 건설"`). Bilingual or English keywords generally improve FTS recall on indie descriptions.
- **`visual_query` (SigLIP 2):** Describe *visual elements visible in screenshots*, not abstract genres — e.g., `"dark hand-drawn 2D gothic underground cavern"`, `"isometric cozy pastel pixel art farm village"`, `"minimalist monochrome line art puzzle UI"`.
- **`audio_query` (CLAP):** Only populate when audio/music is explicitly requested — e.g., `"melancholic piano ambient soundtrack"`, `"heavy synthwave electronic bass"`, `"acoustic folk guitar calm"`.

## Discovery Patterns

### 1. Hidden Indie Gems vs. Mainstream Hits
- **Mainstream / proven picks:** `min_reviews: 2000`, `min_positive_pct: 85`.
- **Hidden gems:** `min_reviews: 50`, `max_reviews: 2000`, `min_positive_pct: 88`, `exclude_coming_soon: true`.
- Run both passes when the user wants a mix of safe classics and lesser-known picks.

### 2. Constraint Relaxation Ladder (When `< 5` Hits Return)
1. Drop or broaden `tags` first (Steam tags are case-sensitive/specific; put concepts into `text_query` instead).
2. Widen `min_playtime_hours` / `max_playtime_hours` or `max_price_cents` (remember catalog prices do not reflect temporary Steam sales).
3. Drop `has_korean_audio` (rare on Steam) while keeping `has_korean_subtitles: true`.
4. Split `text_query` + `visual_query` into separate queries and intersect manually.

## Handling `503` and `429` Responses

- **`503` with `Retry-After: 60` (`00:00 UTC` maintenance):** Daily exclusive catalog embedding batch is running. Inform the user that STEAMCP is in its brief `00:00 UTC` indexing window and retry after ~60 seconds.
- **`503` with `Retry-After: 1` (busy) or `429` (`-32029`):** Shared global budget is momentarily saturated. Wait for `Retry-After` seconds and issue fewer concurrent calls.
