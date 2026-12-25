---
name: steamcp-discovery
description: Multimodal Steam game discovery, recommendation, and pre-purchase verification workflow using STEAMCP tools combined with web research when available. Use whenever the user asks for Steam game recommendations, lookalikes to a reference title, hidden indie gems, or a buy/compare verdict on specific Steam titles.
---

# STEAMCP Game Discovery & Verification Workflow

Follow this 4-phase workflow instead of running a single keyword search. Use STEAMCP tools for catalog recall and ground-truth Steam signals, and combine them with web search (if available in your client) for fresh releases, live pricing/sales, non-Steam references, and community context.

## Phase 1: Clarify Intent & Gather External Context

1. **Extract concrete axes** from the user's request before searching:
   - Reference titles or creators they loved (or disliked).
   - Core gameplay loop / mechanics vs. mood / art style / music.
   - Hard constraints: Korean subtitles or voice (`has_korean_subtitles`, `has_korean_audio`), Steam Deck (`deck_verified`), playtime budget (`min_playtime_hours` / `max_playtime_hours`), price (`max_price_cents` / `is_free`), indie vs. mainstream (`max_reviews` / `min_reviews`), release window, or excluding Early Access.
2. **Ask briefly only when ambiguity blocks precision:** If the prompt is very broad (e.g. "recommend a fun game"), ask 2–3 tight clarifying questions first. If enough constraints exist, state your assumptions and proceed immediately.
3. **Trigger web search (when available in your client):**
   - The user mentions a **non-Steam reference** (console/mobile game, anime, novel, or recent viral meme/slang) → search the web first to identify its core mechanics, art direction, and well-known Steam equivalents before querying STEAMCP.
   - The user asks about **brand-new releases, live discount prices, or recent patch/controversy status** → STEAMCP crawls periodically (14–90 days) and embeds daily at `00:00 UTC`, so verify live pricing and recent events on the web.
4. **Leverage personal Steam context (when available in your client):**
   - If another connected MCP server or tool can read the user's own Steam library, playtime, achievements, or wishlist, consult it to pick high-playtime reference seeds, tailor to their taste, and exclude already-owned titles — while using STEAMCP tools for catalog discovery and verification.

## Phase 2: Multi-Angle Candidate Recall

Choose the mode matching the user's goal (see `references/query-playbook.md` for filter ladders, cost budgets, and indie discovery patterns):

- **Mode A — Reference Title Lookalikes ("games like X"):**
  - Call `find_similar_titles` first with `appid_or_title`, `channels: ["text", "visual", "audio"]`, and `include_valve_graph: true`.
  - If the user wants a twist on the reference (e.g. "Hollow Knight but shorter and cozy" or "with Korean subtitles"), follow up with a targeted `search_titles` query combining the mechanic + constraints.
- **Mode B — Open Taste / Constraint Discovery:**
  - Run **2–3 complementary `search_titles` calls** instead of one generic query:
    1. Mechanics + structured filters (`text_query` + filters).
    2. Visual atmosphere / art-style pass (`text_query` + `visual_query`) when art direction, camera, or mood matters.
    3. Optional hidden-gem pass with `max_reviews` (e.g. `100`–`2500`) and `min_positive_pct` (e.g. `85`) when the user wants lesser-known indie picks.
- **Mode C — Specific Title Verdict / Comparison ("should I buy X?", "X vs Y"):**
  - Skip broad discovery; resolve the AppID via a quick `search_titles` (if unknown) and jump straight to Phase 3.

### Mandatory Channel Guardrails
- Use `visual_query` for art style, palette, camera angle, or visual atmosphere (describe what appears on screenshots in English/Korean).
- Use `audio_query` **ONLY** when the user explicitly asks about music, soundtrack, soundscape, or audio mood. **Omit `audio_query` for purely mechanical or genre queries** to prevent soundtrack-driven genre drift.
- If a strict filter set returns `< 5` results, relax constraints step by step (`tags` → price/playtime bounds → drop secondary channel) rather than stopping at zero results.

## Phase 3: Fact, Review, and Visual Verification

Never recommend a title from `search_titles` snippets alone. For your top **3–5 finalists**:

1. Call **`get_title_details`** and inspect:
   - Positive **and negative** EN/KO reviews for dealbreakers (poor Korean localization, severe bugs/crashes, dead multiplayer, aggressive monetization, abandoned Early Access).
   - Recent patch notes and release/Early Access status.
   - Median playtime, achievements, Steam Deck status, and Korean support.
2. Call **`inspect_title_visuals`** for verified Steam CDN screenshot/GIF URLs and the official Steam store link:
   - If your client environment can fetch or view images/URLs directly, open the screenshots to confirm the art style and UI match the user's taste.
   - Otherwise, rely on `visual_query` + reviews and include the store link and screenshot links in your response.
3. Read `references/verification-rubric.md` when evaluating borderline reviews or comparing multiple finalists.

## Phase 4: Structured Recommendation Output

For each recommended title, present:
- **Title (Korean / English)** + Steam Store link (`https://store.steampowered.com/app/<appid>/`).
- **Why it fits:** Explicit mapping to the user's mechanics, mood, and constraints.
- **Verified signals:** Review sentiment, Korean support, typical playtime, Steam Deck status, and release state.
- **Honest caveats:** Concrete drawbacks surfaced from negative reviews or patch notes (never hide red flags).
- If live pricing or release-week news mattered and could not be checked via web search, note that catalog data reflects periodic crawls rather than live store discounts.
