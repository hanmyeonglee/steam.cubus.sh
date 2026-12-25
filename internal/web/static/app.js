// STEAMCP intro & live status portal (no inline script; CSP script-src 'self').
(() => {
  "use strict";

  const POLL_MS = 20000;
  const $ = (id) => document.getElementById(id);
  const nf = new Intl.NumberFormat("en-US");
  const fmt = (n) => (typeof n === "number" && Number.isFinite(n) ? nf.format(n) : "—");
  let timer = 0;
  let inflight = false;

  function setText(id, value) {
    const el = $(id);
    if (el) el.textContent = value;
  }

  function setState(id, state, text) {
    const el = $(id);
    if (!el) return;
    el.dataset.state = state;
    if (text !== undefined) el.textContent = text;
  }

  function setEndpoint(url) {
    document.querySelectorAll(".js-endpoint").forEach((el) => { el.textContent = url; });
  }

  function formatUptime(sec) {
    if (typeof sec !== "number" || sec < 0) return "—";
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    if (d > 0) return `${d}d ${h}h`;
    if (h > 0) return `${h}h ${m}m`;
    return `${m}m ${Math.floor(sec % 60)}s`;
  }

  function pct(part, total) {
    if (!total || typeof part !== "number") return "";
    return ` · ${Math.round((part / total) * 100)}%`;
  }

  // Maps component strings onto the four visual states used by CSS.
  function componentState(value) {
    if (value === "ok") return "ok";
    if (value === "degraded") return "degraded";
    if (value === "unhealthy") return "unhealthy";
    if (value === "disabled") return "off";
    return "unknown";
  }

  function workerLabel(w) {
    if (!w) return ["unknown", "—"];
    if (!w.enabled) return ["off", `paused · ${w.phase || "idle"}`];
    return ["ok", w.phase || "idle"];
  }

  function renderOverall(state, word) {
    setState("status-bar", state);
    setText("status-word", word);
    setState("status-chip", state);
    setText("status-chip-text", word.toLowerCase());
  }

  function render(h) {
    const words = { ok: "OPERATIONAL", maintenance: "MAINTENANCE", degraded: "DEGRADED", unhealthy: "UNHEALTHY" };
    const visual = { ok: "ok", maintenance: "degraded", degraded: "degraded", unhealthy: "unhealthy" };
    const overall = visual[h.status] || "unknown";
    renderOverall(overall, words[h.status] || "UNKNOWN");

    const checked = h.checked_at ? new Date(h.checked_at) : null;
    setText("checked-at", checked && !Number.isNaN(checked.getTime()) ? checked.toLocaleTimeString() : "—");
    setText("uptime", formatUptime(h.uptime_seconds));

    if (h.mcp_endpoint) setEndpoint(h.mcp_endpoint);

    const isPublic = h.auth_mode === "public";
    setText("auth-mode", isPublic ? "Read-only · public, no sign-in" : "Read-only · OAuth 2.1 or Bearer token");
    $("signin-link").hidden = isPublic;
    if (isPublic) {
      setText("step-auth-title", "No sign-in needed");
      setText("step-auth-body", "This instance runs in public mode. Connect and call tools right away; no token required.");
    }

    const c = h.components || {};
    setState("c-db", componentState(c.database), c.database || "—");
    setState("c-gpu", componentState(c.gpu_worker), c.gpu_worker || "—");
    const [crawlState, crawlText] = workerLabel(c.crawler);
    setState("c-crawler", crawlState, crawlText);
    const [embState, embText] = workerLabel(c.embedder);
    setState("c-embedder", embState, embText);

    const rl = h.rate_limit;
    if (rl) {
      const avail = Math.max(0, Math.floor(rl.available || 0));
      const ratio = rl.capacity > 0 ? Math.min(1, avail / rl.capacity) : 0;
      setText("rl-available", fmt(avail));
      setText("rl-capacity", fmt(rl.capacity));
      const load = rl.load_state || "unknown";
      const gaugeState = load === "saturated" ? "unhealthy" : load === "busy" ? "degraded" : "ok";
      const gauge = $("rl-gauge");
      gauge.dataset.state = gaugeState;
      gauge.setAttribute("aria-label", `Budget available: ${Math.round(ratio * 100)}%`);
      $("rl-fill").style.setProperty("--fill", `${(ratio * 100).toFixed(1)}%`);
      setState("rl-load", gaugeState, `${load} · ${rl.utilization_pct ?? 0}%`);
      setText("rl-refill", `${fmt(rl.refill_per_sec)} / s`);
      setText("rl-totals", `${fmt(rl.total_allowed)} / ${fmt(rl.total_rejected)}`);
      if (rl.tool_costs) {
        document.querySelectorAll("[data-cost]").forEach((el) => {
          const cost = rl.tool_costs[el.dataset.cost];
          if (typeof cost === "number") el.textContent = String(cost).padStart(2, "0");
        });
      }
    }

    const cat = h.catalog;
    if (cat) {
      const t = cat.total_titles;
      setText("k-titles", fmt(t));
      setText("k-text", fmt(cat.text_embedded) + pct(cat.text_embedded, t));
      setText("k-audio", fmt(cat.audio_embedded) + pct(cat.audio_embedded, t));
      setText("k-visual", fmt(cat.visual_embedded_titles) + pct(cat.visual_embedded_titles, t));
      setText("k-frames", fmt(cat.visual_embedded_frames));
      setText("k-reviews", fmt(cat.reviews_count));
      setText("k-tags", fmt(cat.tags_count));
    }
  }

  async function refresh() {
    if (inflight) return;
    inflight = true;
    try {
      const res = await fetch("/api/v1/health", { headers: { Accept: "application/json" }, cache: "no-store" });
      if (res.status === 429) {
        const wait = res.headers.get("Retry-After") || "a few";
        renderOverall("degraded", "RATE LIMITED");
        setText("checked-at", `retry in ${wait}s`);
        return;
      }
      // 503 still carries a JSON health body describing what is down.
      render(await res.json());
    } catch {
      renderOverall("unhealthy", "UNREACHABLE");
    } finally {
      inflight = false;
    }
  }

  function schedule() {
    clearInterval(timer);
    if (!document.hidden) timer = setInterval(refresh, POLL_MS);
  }

  async function copyFrom(btn) {
    const src = document.querySelector(btn.dataset.copy);
    if (!src) return;
    const label = btn.textContent;
    try {
      await navigator.clipboard.writeText(src.textContent.trim());
      btn.textContent = "Copied";
    } catch {
      btn.textContent = "Press ⌘/Ctrl+C";
      const range = document.createRange();
      range.selectNodeContents(src);
      const sel = window.getSelection();
      sel.removeAllRanges();
      sel.addRange(range);
    }
    setTimeout(() => { btn.textContent = label; }, 1600);
  }

  document.addEventListener("DOMContentLoaded", () => {
    setEndpoint(`${window.location.origin}/mcp`);
    document.querySelectorAll("[data-copy]").forEach((btn) => btn.addEventListener("click", () => copyFrom(btn)));
    $("refresh").addEventListener("click", refresh);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) refresh();
      schedule();
    });
    refresh();
    schedule();
  });
})();
