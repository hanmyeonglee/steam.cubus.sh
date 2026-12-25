// STEAMCP minimal status & copy interactions (no inline script; CSP script-src 'self').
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

  function renderOverall(state, word) {
    setState("status-bar", state);
    setText("status-word", word);
    setState("status-chip", state);
    setText("status-chip-text", word.toLowerCase());
  }

  function render(h) {
    const words = { ok: "OPERATIONAL", maintenance: "MAINTENANCE", degraded: "DEGRADED", unhealthy: "UNHEALTHY" };
    const visual = { ok: "ok", maintenance: "degraded", degraded: "degraded", unhealthy: "unhealthy" };
    renderOverall(visual[h.status] || "unknown", words[h.status] || "UNKNOWN");

    if (h.mcp_endpoint) setEndpoint(h.mcp_endpoint);

    const signin = $("signin-link");
    if (signin) signin.hidden = h.auth_mode === "public";

    if (h.rate_limit) {
      const load = h.rate_limit.load_state || "unknown";
      const loadState = load === "saturated" ? "unhealthy" : load === "busy" ? "degraded" : "ok";
      setState("rl-load", loadState, load);
    }

    if (h.catalog) {
      setText("k-titles", fmt(h.catalog.total_titles));
    }
  }

  async function refresh() {
    if (inflight) return;
    inflight = true;
    try {
      const res = await fetch("/api/v1/health", { headers: { Accept: "application/json" }, cache: "no-store" });
      if (res.status === 429) {
        renderOverall("degraded", "RATE LIMITED");
        return;
      }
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
    const refreshBtn = $("refresh");
    if (refreshBtn) refreshBtn.addEventListener("click", refresh);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) refresh();
      schedule();
    });
    refresh();
    schedule();
  });
})();
