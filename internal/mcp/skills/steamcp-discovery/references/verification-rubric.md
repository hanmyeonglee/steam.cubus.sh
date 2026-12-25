# STEAMCP Candidate Verification & Comparison Rubric

Use this rubric during Phase 3 (`get_title_details` + `inspect_title_visuals`) before recommending a game or answering "should I buy X?" / "X vs Y?".

## Red Flags to Check in `get_title_details`

1. **Korean localization traps:** Even when `has_korean_subtitles` is `true`, check Korean reviews for machine-translation complaints, broken fonts, or untranslated DLC/updates. Call this out explicitly.
2. **Abandoned Early Access:** If `is_early_access` is `true`, inspect `patch_notes` dates and negative reviews. Warn clearly if updates stopped for months or core promises remain unfinished.
3. **Dead multiplayer / server dependency:** For co-op or PvP titles, check recent negative reviews for empty matchmaking, server shutdowns, or forced third-party launchers/anti-cheat breaking Steam Deck.
4. **Performance & technical debt:** Flag recurring mentions of stuttering, crashes, save corruption, or broken controller/Deck support.
5. **Monetization shift:** For free-to-play or live-service games, surface pay-to-win, aggressive DLC fragmentation, or recent review-bombing causes.

## Visual Inspection (`inspect_title_visuals`)

- Confirm the actual in-game camera angle (top-down, isometric, side-scroller, first-person), UI density, and color palette match what the user asked for.
- Distinguish promotional key art (`header`) from actual gameplay (`screenshot`, `gif`) — never judge gameplay feel from header art alone.

## Buy Verdict & Side-by-Side Comparison Format

When comparing 2–3 titles or giving a buy/skip verdict, organize around:
- **Core Loop & Feel:** What the player actually spends 80% of their time doing.
- **Session Length & Total Volume:** Median playtime and replayability.
- **Strengths (Verified):** Backed by consistent positive review themes.
- **Risks / Dealbreakers (Verified):** Backed by negative reviews or patch history.
- **Clear Pick Rule:** "Pick **A** if you want ..., pick **B** if you want ..., skip if ...".
