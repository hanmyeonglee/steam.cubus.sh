const POLL_INTERVAL_MS = 15_000;
const THEME_STORAGE_KEY = "steamcp-theme";

const el = {
  brandLogo: document.getElementById("brand-logo"),
  statusBadge: document.getElementById("status-badge"),
  themeBtn: document.getElementById("theme-btn"),
  refreshBtn: document.getElementById("refresh-btn"),
  errorBanner: document.getElementById("error-banner"),
  authModeBadge: document.getElementById("auth-mode-badge"),
  mcpUrl: document.getElementById("mcp-url"),
  copyUrlBtn: document.getElementById("copy-url-btn"),
  copyJsonBtn: document.getElementById("copy-json-btn"),
  mcpJsonSnippet: document.getElementById("mcp-json-snippet"),
  lastChecked: document.getElementById("last-checked"),

  dbPill: document.getElementById("db-pill"),
  dbValue: document.getElementById("db-value"),
  gpuPill: document.getElementById("gpu-pill"),
  gpuValue: document.getElementById("gpu-value"),
  rlPill: document.getElementById("rl-pill"),
  rlValue: document.getElementById("rl-value"),
  rlTrack: document.getElementById("rl-track"),
  rlBar: document.getElementById("rl-bar"),
  rlSub: document.getElementById("rl-sub"),
  workerPill: document.getElementById("worker-pill"),
  uptimeValue: document.getElementById("uptime-value"),
  workerSub: document.getElementById("worker-sub"),

  catalogSummaryMeta: document.getElementById("catalog-summary-meta"),
  covTextLabel: document.getElementById("cov-text-label"),
  covTextTrack: document.getElementById("cov-text-track"),
  covTextBar: document.getElementById("cov-text-bar"),
  covVisualLabel: document.getElementById("cov-visual-label"),
  covVisualTrack: document.getElementById("cov-visual-track"),
  covVisualBar: document.getElementById("cov-visual-bar"),
  covAudioLabel: document.getElementById("cov-audio-label"),
  covAudioTrack: document.getElementById("cov-audio-track"),
  covAudioBar: document.getElementById("cov-audio-bar"),

  ratePolicyMeta: document.getElementById("rate-policy-meta"),
  footerMeta: document.getElementById("footer-meta"),
};

let currentEndpoint = `${window.location.origin}/mcp`;

function readStoredTheme() {
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY);
    if (saved === "light" || saved === "dark") return saved;
  } catch {
    // Ignore storage restriction errors.
  }
  return null;
}

function resolveInitialTheme() {
  const saved = readStoredTheme();
  if (saved) return saved;
  return window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
}

function applyTheme(theme, persist) {
  const normalized = theme === "light" ? "light" : "dark";
  document.documentElement.dataset.theme = normalized;
  if (el.brandLogo) {
    el.brandLogo.src = normalized === "light" ? "/static/icons/icon-light-128.png" : "/static/icons/icon-dark-128.png";
  }
  if (el.themeBtn) {
    el.themeBtn.textContent = normalized === "light" ? "THEME: LIGHT" : "THEME: DARK";
    el.themeBtn.setAttribute("aria-pressed", normalized === "light" ? "true" : "false");
  }
  if (persist) {
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, normalized);
    } catch {
      // Ignore storage restriction errors.
    }
  }
}

function fmtInt(n) {
  if (typeof n !== "number" || !Number.isFinite(n)) return "--";
  return n.toLocaleString("en-US");
}

function fmtUptime(sec) {
  if (typeof sec !== "number" || !Number.isFinite(sec) || sec < 0) return "--";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = Math.floor(sec % 60);
  if (d > 0) return `${d}d ${h}h ${m}m`;
  if (h > 0) return `${h}h ${m}m ${s}s`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

function setPill(node, text, tone) {
  if (!node) return;
  node.textContent = text;
  node.className = `mini-pill mono pill-${tone}`;
}

function renderSnippet(url) {
  const snippet = JSON.stringify(
    {
      mcpServers: {
        steamcp: {
          url,
        },
      },
    },
    null,
    2
  );
  if (el.mcpUrl) el.mcpUrl.textContent = url;
  if (el.mcpJsonSnippet) el.mcpJsonSnippet.textContent = snippet;
  return snippet;
}

async function copyText(text, btn, idleLabel) {
  try {
    await navigator.clipboard.writeText(text);
    btn.textContent = "COPIED";
    window.setTimeout(() => {
      btn.textContent = idleLabel;
    }, 1500);
  } catch {
    btn.textContent = "FAILED";
    window.setTimeout(() => {
      btn.textContent = idleLabel;
    }, 1500);
  }
}

function setCoverage(trackEl, barEl, labelEl, done, total, suffix = "") {
  if (!barEl || !labelEl) return;
  const pct = total > 0 ? Math.min(100, (done / total) * 100) : 0;
  barEl.style.width = `${pct.toFixed(1)}%`;
  if (trackEl) trackEl.setAttribute("aria-valuenow", String(Math.round(pct)));
  labelEl.textContent = `${fmtInt(done)} / ${fmtInt(total)} (${pct.toFixed(1)}%)${suffix}`;
}

function showError(msg) {
  if (!el.errorBanner) return;
  if (!msg) {
    el.errorBanner.textContent = "";
    el.errorBanner.classList.add("is-hidden");
    return;
  }
  el.errorBanner.textContent = msg;
  el.errorBanner.classList.remove("is-hidden");
}

function renderHealth(data) {
  showError("");

  if (data.mcp_endpoint) {
    currentEndpoint = data.mcp_endpoint;
    renderSnippet(currentEndpoint);
  }

  // Overall status pill
  const status = String(data.status || "unknown").toLowerCase();
  if (el.statusBadge) {
    if (status === "ok") {
      el.statusBadge.textContent = "HEALTH // ONLINE";
      el.statusBadge.className = "status-pill status-ok mono";
    } else if (status === "degraded") {
      el.statusBadge.textContent = "HEALTH // DEGRADED";
      el.statusBadge.className = "status-pill status-warn mono";
    } else {
      el.statusBadge.textContent = "HEALTH // UNHEALTHY";
      el.statusBadge.className = "status-pill status-err mono";
    }
  }

  // Auth mode pill
  if (el.authModeBadge) {
    if (data.auth_mode === "public") {
      el.authModeBadge.textContent = "PUBLIC // NO LOGIN";
      el.authModeBadge.className = "mode-badge mode-public mono";
    } else {
      el.authModeBadge.textContent = "AUTH // OAUTH 2.1 / BEARER";
      el.authModeBadge.className = "mode-badge mode-auth mono";
    }
  }

  // Last checked timestamp
  if (el.lastChecked && data.checked_at) {
    const dt = new Date(data.checked_at);
    const ts = Number.isNaN(dt.getTime()) ? data.checked_at : dt.toLocaleTimeString("ko-KR", { hour12: false });
    el.lastChecked.textContent = `UPDATED // ${ts}`;
  }

  // Database
  const dbState = data.components?.database || "unhealthy";
  if (dbState === "ok") {
    setPill(el.dbPill, "OK", "ok");
    el.dbValue.textContent = "CONNECTED";
  } else {
    setPill(el.dbPill, "DOWN", "err");
    el.dbValue.textContent = "UNREACHABLE";
  }

  // GPU Worker
  const gpuState = data.components?.gpu_worker || "disabled";
  if (gpuState === "ok") {
    setPill(el.gpuPill, "OK", "ok");
    el.gpuValue.textContent = "ONLINE";
  } else if (gpuState === "degraded") {
    setPill(el.gpuPill, "DEGRADED", "warn");
    el.gpuValue.textContent = "FTS FALLBACK";
  } else {
    setPill(el.gpuPill, "DISABLED", "muted");
    el.gpuValue.textContent = "OFFLINE";
  }

  // Global Rate Budget
  const rl = data.rate_limit;
  if (rl) {
    const state = String(rl.load_state || "healthy").toLowerCase();
    const tone = state === "healthy" ? "ok" : state === "busy" ? "warn" : "err";
    setPill(el.rlPill, state.toUpperCase(), tone);
    el.rlValue.textContent = `${rl.available} / ${rl.capacity}`;
    const availPct = rl.capacity > 0 ? Math.max(0, Math.min(100, (rl.available / rl.capacity) * 100)) : 0;
    el.rlBar.style.width = `${availPct.toFixed(1)}%`;
    if (el.rlTrack) el.rlTrack.setAttribute("aria-valuenow", String(Math.round(availPct)));
    el.rlSub.textContent = `REFILL ${rl.refill_per_sec}/s · OK ${fmtInt(rl.total_allowed)} · 429 ${fmtInt(rl.total_rejected)}`;
    if (el.ratePolicyMeta) {
      el.ratePolicyMeta.textContent = `GLOBAL ${rl.refill_per_sec}/s · BURST ${rl.capacity} · NO PER-IP LIMIT`;
    }
    if (rl.tool_costs) {
      for (const [tool, cost] of Object.entries(rl.tool_costs)) {
        const badge = document.getElementById(`cost-${tool}`);
        if (badge) badge.textContent = `COST ${cost}`;
      }
    }
  } else {
    setPill(el.rlPill, "N/A", "muted");
    el.rlValue.textContent = "--";
    el.rlSub.textContent = "TELEMETRY UNAVAILABLE";
  }

  // Workers & Uptime
  const crawlerPhase = data.components?.crawler?.phase || "idle";
  const embedderPhase = data.components?.embedder?.phase || "idle";
  const activeWorker = crawlerPhase !== "idle" || embedderPhase !== "idle";
  setPill(el.workerPill, activeWorker ? "ACTIVE" : "IDLE", activeWorker ? "info" : "ok");
  el.uptimeValue.textContent = fmtUptime(data.uptime_seconds);
  el.workerSub.textContent = `CRAWL:${crawlerPhase.toUpperCase()} · EMBED:${embedderPhase.toUpperCase()}`;

  // Catalog coverage
  const cat = data.catalog;
  if (cat) {
    const total = cat.total_titles || 0;
    el.catalogSummaryMeta.textContent = `${fmtInt(total)} TITLES · ${fmtInt(cat.reviews_count)} REVIEWS · ${fmtInt(cat.tags_count)} TAGS`;
    setCoverage(el.covTextTrack, el.covTextBar, el.covTextLabel, cat.text_embedded || 0, total);
    setCoverage(
      el.covVisualTrack,
      el.covVisualBar,
      el.covVisualLabel,
      cat.visual_embedded_titles || 0,
      total,
      ` · ${fmtInt(cat.visual_embedded_frames || 0)} frames`
    );
    setCoverage(el.covAudioTrack, el.covAudioBar, el.covAudioLabel, cat.audio_embedded || 0, total);
  } else {
    el.catalogSummaryMeta.textContent = "CATALOG UNAVAILABLE";
  }
}

async function fetchHealth() {
  if (el.refreshBtn) el.refreshBtn.disabled = true;
  try {
    const res = await fetch("/api/v1/health", {
      headers: { Accept: "application/json" },
      cache: "no-store",
    });
    const data = await res.json();
    renderHealth(data);
  } catch (err) {
    if (el.statusBadge) {
      el.statusBadge.textContent = "HEALTH // UNREACHABLE";
      el.statusBadge.className = "status-pill status-err mono";
    }
    showError(`[ERR] 상태 조회 실패: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    if (el.refreshBtn) el.refreshBtn.disabled = false;
  }
}

applyTheme(resolveInitialTheme(), false);

if (window.matchMedia) {
  const lightMedia = window.matchMedia("(prefers-color-scheme: light)");
  lightMedia.addEventListener("change", (ev) => {
    if (!readStoredTheme()) {
      applyTheme(ev.matches ? "light" : "dark", false);
    }
  });
}

el.themeBtn?.addEventListener("click", () => {
  const next = document.documentElement.dataset.theme === "light" ? "dark" : "light";
  applyTheme(next, true);
});

renderSnippet(currentEndpoint);

el.copyUrlBtn?.addEventListener("click", () => {
  copyText(currentEndpoint, el.copyUrlBtn, "COPY");
});

el.copyJsonBtn?.addEventListener("click", () => {
  copyText(el.mcpJsonSnippet?.textContent || "", el.copyJsonBtn, "COPY");
});

el.refreshBtn?.addEventListener("click", () => {
  fetchHealth();
});

fetchHealth();
window.setInterval(fetchHealth, POLL_INTERVAL_MS);
