/**
 * Strict-CSP vanilla ES module UI for steam.cubus.sh.
 * Minimal query deck, clean game cards (image, title, price, actions),
 * and focused detail dossier (without reviews/achievements).
 */

const PAGE_SIZE = 20;

const ALLOWED_IMAGE_HOSTS = new Set([
  "shared.fastly.steamstatic.com",
  "shared.akamai.steamstatic.com",
  "clan.fastly.steamstatic.com",
  "cdn.akamai.steamstatic.com",
  "cdn.cloudflare.steamstatic.com",
  "steamcdn-a.akamaihd.net",
  "steamstore-a.akamaihd.net",
  "steamuserimages-a.akamaihd.net",
  "media.st.dl.eccdnx.com",
]);

const state = {
  offset: 0,
  total: 0,
  similarMode: false,
  similarSeedAppid: null,
  similarSeedName: "",
  activeAbort: null,
  searchSeq: 0,
  modalAbort: null,
  modalSeq: 0,
};

function el(tag, className = "", text = "") {
  const node = document.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== "" && text !== null && text !== undefined) {
    node.textContent = String(text);
  }
  return node;
}

function clearNode(node) {
  while (node.firstChild) {
    node.removeChild(node.firstChild);
  }
}

function sanitizeImageUrl(rawUrl) {
  if (typeof rawUrl !== "string") {
    return null;
  }
  const trimmed = rawUrl.trim();
  if (!trimmed) {
    return null;
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "https:") {
      return null;
    }
    if (parsed.username || parsed.password || parsed.port) {
      return null;
    }
    const host = parsed.hostname.toLowerCase();
    if (ALLOWED_IMAGE_HOSTS.has(host)) {
      return parsed.href;
    }
  } catch {
    return null;
  }
  return null;
}

function formatPrice(title) {
  if (title.is_free) {
    return { text: "FREE", free: true };
  }
  if (title.price_cents === null || title.price_cents === undefined) {
    return { text: "TBA", free: false };
  }
  const currency = (title.currency || "USD").toUpperCase();
  if (currency === "KRW") {
    return { text: `₩${Math.round(title.price_cents / 100).toLocaleString("ko-KR")}`, free: false };
  }
  const amount = (title.price_cents / 100).toFixed(2);
  return { text: currency === "USD" ? `$${amount}` : `${amount} ${currency}`, free: false };
}

function formatPlaytime(minutes) {
  if (minutes === null || minutes === undefined || minutes <= 0) {
    return null;
  }
  const hours = minutes / 60;
  return hours >= 10 ? `${Math.round(hours)}h` : `${hours.toFixed(1)}h`;
}

function formatNumber(num) {
  return Number(num || 0).toLocaleString("ko-KR");
}

function setError(message) {
  const banner = document.getElementById("error-banner");
  if (!message) {
    banner.textContent = "";
    banner.classList.add("is-hidden");
    return;
  }
  banner.textContent = message;
  banner.classList.remove("is-hidden");
}

function formatErrorDetail(detail, status) {
  if (typeof detail === "string" && detail.trim()) {
    return detail;
  }
  if (Array.isArray(detail) && detail.length > 0) {
    return detail
      .map((item) => {
        if (item && typeof item === "object") {
          const loc = Array.isArray(item.loc) ? item.loc.filter((p) => p !== "body").join(".") : "";
          const msg = item.msg || "잘못된 입력값";
          return loc ? `${loc}: ${msg}` : msg;
        }
        return String(item);
      })
      .join(" / ");
  }
  return `요청 실패 (HTTP ${status})`;
}

async function fetchJson(url, options = {}) {
  const resp = await fetch(url, options);
  const contentType = resp.headers.get("content-type") || "";
  const isJson = contentType.includes("application/json");
  const payload = isJson ? await resp.json() : null;
  if (!resp.ok) {
    const detail = payload && (payload.detail || payload.error);
    throw new Error(formatErrorDetail(detail, resp.status));
  }
  return payload;
}

function collectSearchPayload(offset) {
  const textQuery = document.getElementById("text-query").value.trim() || null;
  const visualQuery = document.getElementById("visual-query").value.trim() || null;
  const audioQuery = document.getElementById("audio-query").value.trim() || null;

  return {
    text_query: textQuery,
    visual_query: visualQuery,
    audio_query: audioQuery,
    limit: PAGE_SIZE,
    offset,
  };
}

async function loadCatalogStats() {
  const badge = document.getElementById("status-badge");
  const footer = document.getElementById("footer-stats-summary");
  try {
    const stats = await fetchJson("/api/v1/stats");
    const total = stats.total_titles || 0;
    const embedded = stats.text_embedded || 0;
    const embedChannel = stats.embedder && stats.embedder.active_channel;

    badge.classList.remove("status-ok", "status-busy", "status-idle");
    if (embedChannel) {
      badge.textContent = `INDEXING:${embedChannel.toUpperCase()} // ${formatNumber(embedded)}`;
      badge.classList.add("status-busy");
    } else {
      badge.textContent = `ONLINE // ${formatNumber(total)} TITLES`;
      badge.classList.add("status-ok");
    }

    if (footer) {
      footer.textContent = `TITLES ${formatNumber(total)} · VEC ${formatNumber(embedded)}`;
    }
  } catch {
    badge.textContent = "OFFLINE";
  }
}

function buildSafeImage(url, alt, className) {
  const safe = sanitizeImageUrl(url);
  if (!safe) {
    return el("div", "card-thumb-fallback", "NO SIGNAL");
  }
  const img = el("img", className);
  img.src = safe;
  img.alt = alt;
  img.loading = "lazy";
  img.decoding = "async";
  img.referrerPolicy = "no-referrer";
  img.addEventListener("error", () => {
    const fallback = el("div", "card-thumb-fallback", "NO SIGNAL");
    if (img.parentNode) {
      img.parentNode.replaceChild(fallback, img);
    }
  });
  return img;
}

function buildGameCard(hit) {
  const t = hit.title;
  const card = el("article", "game-card");

  const media = el("div", "card-media");
  media.appendChild(buildSafeImage(t.header_image_url, t.name, "card-thumb"));
  card.appendChild(media);

  const body = el("div", "card-body");

  const titleRow = el("div", "card-title-row");
  const displayName = t.name_ko && t.name_ko !== t.name ? t.name_ko : t.name;
  titleRow.appendChild(el("h3", "card-title", displayName));

  const priceInfo = formatPrice(t);
  titleRow.appendChild(el("span", `price-tag${priceInfo.free ? " is-free" : ""}`, priceInfo.text));
  body.appendChild(titleRow);

  const actions = el("div", "card-actions");
  const detailBtn = el("button", "btn btn-secondary btn-sm", "상세 보기");
  detailBtn.type = "button";
  detailBtn.addEventListener("click", () => {
    openTitleModal(t.appid);
  });

  const similarBtn = el("button", "btn btn-ghost btn-sm", "유사 게임 찾기");
  similarBtn.type = "button";
  similarBtn.addEventListener("click", () => {
    runSimilarSearch(t.appid, displayName);
  });

  actions.appendChild(detailBtn);
  actions.appendChild(similarBtn);
  body.appendChild(actions);

  card.appendChild(body);
  return card;
}

function renderActiveChannels(channels) {
  const container = document.getElementById("active-channels");
  clearNode(container);
  for (const ch of channels || []) {
    container.appendChild(el("span", "badge badge-accent mono", ch.toUpperCase()));
  }
}

function renderResults(hits, total, activeChannels, summaryLabel) {
  const grid = document.getElementById("results-grid");
  clearNode(grid);

  document.getElementById("results-summary").textContent = summaryLabel;
  renderActiveChannels(activeChannels);

  if (!hits || hits.length === 0) {
    grid.appendChild(
      el("div", "empty-state", "NO MATCH // 조건에 맞는 Steam 게임이 없습니다.")
    );
  } else {
    for (const hit of hits) {
      grid.appendChild(buildGameCard(hit));
    }
  }

  const prevBtn = document.getElementById("prev-page-btn");
  const nextBtn = document.getElementById("next-page-btn");
  const pageInd = document.getElementById("page-indicator");

  if (state.similarMode) {
    prevBtn.disabled = true;
    nextBtn.disabled = true;
    pageInd.textContent = "1 / 1";
  } else {
    const totalPages = Math.max(1, Math.ceil((total || 0) / PAGE_SIZE));
    const currentPage = Math.floor(state.offset / PAGE_SIZE) + 1;
    prevBtn.disabled = state.offset <= 0;
    nextBtn.disabled = state.offset + PAGE_SIZE >= (total || 0);
    pageInd.textContent = `${currentPage} / ${totalPages}`;
  }
}

async function runSearch({ resetOffset = false, targetOffset = null } = {}) {
  const nextOffset = targetOffset !== null ? targetOffset : (resetOffset ? 0 : state.offset);
  state.similarMode = false;
  document.getElementById("similar-banner").classList.add("is-hidden");
  setError("");

  if (state.activeAbort) {
    state.activeAbort.abort();
  }
  const controller = new AbortController();
  state.activeAbort = controller;
  const seq = ++state.searchSeq;

  const payload = collectSearchPayload(nextOffset);
  const submitBtn = document.getElementById("search-submit-btn");
  submitBtn.disabled = true;
  document.getElementById("results-summary").textContent = "SCANNING // 검색 중...";

  try {
    const data = await fetchJson("/api/v1/search", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
      signal: controller.signal,
    });
    if (state.searchSeq !== seq) {
      return;
    }
    state.offset = nextOffset;
    state.total = data.total || 0;
    renderResults(
      data.hits || [],
      state.total,
      data.active_channels || [],
      `RESULTS // ${formatNumber(state.total)}개 중 ${(data.hits || []).length}개`
    );
  } catch (err) {
    if (err.name === "AbortError" || state.searchSeq !== seq) {
      return;
    }
    setError(err.message || "검색 요청 중 오류가 발생했습니다.");
    document.getElementById("results-summary").textContent = "ERROR // 검색 실패";
  } finally {
    if (state.searchSeq === seq) {
      submitBtn.disabled = false;
      state.activeAbort = null;
    }
  }
}

async function runSimilarSearch(appid, titleName) {
  if (state.activeAbort) {
    state.activeAbort.abort();
  }
  const controller = new AbortController();
  state.activeAbort = controller;
  const seq = ++state.searchSeq;

  state.similarMode = true;
  state.similarSeedAppid = appid;
  state.similarSeedName = titleName;
  setError("");

  const banner = document.getElementById("similar-banner");
  document.getElementById("similar-seed-label").textContent = `${titleName} (#${appid})`;
  banner.classList.remove("is-hidden");
  document.getElementById("results-summary").textContent = "SCANNING // 유사 게임 탐색 중...";
  const submitBtn = document.getElementById("search-submit-btn");
  submitBtn.disabled = false;

  try {
    const data = await fetchJson(`/api/v1/titles/${encodeURIComponent(appid)}/similar?limit=24`, {
      signal: controller.signal,
    });
    if (state.searchSeq !== seq) {
      return;
    }
    const hits = data.hits || [];
    renderResults(
      hits,
      hits.length,
      data.active_channels || [],
      `SIMILAR // ${titleName} 기준 ${hits.length}개`
    );
  } catch (err) {
    if (err.name === "AbortError" || state.searchSeq !== seq) {
      return;
    }
    setError(err.message || "유사 게임을 불러오지 못했습니다.");
    document.getElementById("results-summary").textContent = "ERROR // 유사 게임 탐색 실패";
  } finally {
    if (state.searchSeq === seq) {
      state.activeAbort = null;
    }
  }
}

async function openTitleModal(appid) {
  if (state.modalAbort) {
    state.modalAbort.abort();
  }
  const controller = new AbortController();
  state.modalAbort = controller;
  const seq = ++state.modalSeq;

  const dialog = document.getElementById("detail-dialog");
  const titleEl = document.getElementById("detail-title");
  const subtitleEl = document.getElementById("detail-subtitle");
  const bodyEl = document.getElementById("modal-body");

  titleEl.textContent = `LOADING // #${appid}`;
  subtitleEl.textContent = "";
  clearNode(bodyEl);
  bodyEl.appendChild(el("p", "detail-text", "상세 정보를 가져오는 중입니다..."));

  if (!dialog.open) {
    dialog.showModal();
  }

  try {
    const details = await fetchJson(`/api/v1/titles/${encodeURIComponent(appid)}`, {
      signal: controller.signal,
    });
    if (state.modalSeq !== seq) {
      return;
    }
    const t = details.title;
    const displayName = t.name_ko && t.name_ko !== t.name ? `${t.name_ko} (${t.name})` : t.name;
    titleEl.textContent = displayName;
    const subParts = [];
    if (t.developers && t.developers.length) {
      subParts.push(`DEV: ${t.developers.join(", ")}`);
    }
    if (t.release_date) {
      subParts.push(`REL: ${t.release_date}`);
    }
    subParts.push(`APPID: ${t.appid}`);
    subtitleEl.textContent = subParts.join(" · ");

    clearNode(bodyEl);

    // Hero section
    const hero = el("div", "detail-hero");
    const safeHeader = sanitizeImageUrl(t.header_image_url);
    if (safeHeader) {
      hero.appendChild(buildSafeImage(safeHeader, t.name, "detail-hero-img"));
    }
    const heroInfo = el("div", "detail-hero-info");
    const metaBadges = el("div", "badge-row");
    const price = formatPrice(t);
    metaBadges.appendChild(el("span", `price-tag${price.free ? " is-free" : ""}`, price.text));
    const playText = formatPlaytime(t.median_playtime_minutes);
    if (playText) {
      metaBadges.appendChild(el("span", "badge", `PLAYTIME ${playText}`));
    }
    if (t.metacritic_score) {
      metaBadges.appendChild(el("span", "badge badge-accent", `METACRITIC ${t.metacritic_score}`));
    }
    if (t.deck_category && t.deck_category !== "unknown") {
      metaBadges.appendChild(el("span", "badge", `DECK: ${t.deck_category.toUpperCase()}`));
    }
    heroInfo.appendChild(metaBadges);

    const shortDesc = t.short_description_ko || t.short_description || "";
    if (shortDesc) {
      heroInfo.appendChild(el("p", "detail-text", shortDesc));
    }

    const linkRow = el("div", "card-actions");
    const storeLink = el("a", "btn btn-secondary btn-sm", "STEAM 상점 열기");
    storeLink.href = `https://store.steampowered.com/app/${encodeURIComponent(t.appid)}/`;
    storeLink.target = "_blank";
    storeLink.rel = "noopener noreferrer";
    linkRow.appendChild(storeLink);

    const findSimBtn = el("button", "btn btn-ghost btn-sm", "유사 게임 전체 보기");
    findSimBtn.type = "button";
    findSimBtn.addEventListener("click", () => {
      dialog.close();
      runSimilarSearch(t.appid, t.name_ko || t.name);
    });
    linkRow.appendChild(findSimBtn);
    heroInfo.appendChild(linkRow);
    hero.appendChild(heroInfo);
    bodyEl.appendChild(hero);

    // Tags
    if (details.tags && details.tags.length > 0) {
      const tagSec = el("section");
      tagSec.appendChild(el("h3", "detail-section-title", "TAGS"));
      const row = el("div", "badge-row");
      for (const tag of details.tags.slice(0, 12)) {
        const label = tag.name_ko ? `${tag.name_ko} (${tag.name_en})` : tag.name_en;
        row.appendChild(el("span", "badge", label));
      }
      tagSec.appendChild(row);
      bodyEl.appendChild(tagSec);
    }

    // Inline GIFs & Screenshots
    const isImageAsset = (rawUrl) => {
      try {
        const p = new URL(rawUrl).pathname.toLowerCase();
        return !p.endsWith(".mp4") && !p.endsWith(".webm");
      } catch {
        return false;
      }
    };
    const visualUrls = [
      ...(details.inline_gifs || []).filter(isImageAsset).slice(0, 4),
      ...(details.screenshots || []).filter(isImageAsset).slice(0, 8),
    ];
    const safeVisuals = visualUrls.map(sanitizeImageUrl).filter(Boolean);
    if (safeVisuals.length > 0) {
      const mediaSec = el("section");
      mediaSec.appendChild(el("h3", "detail-section-title", "VISUAL FEED // 클릭하여 확대"));
      const gallery = el("div", "media-gallery");
      for (const url of safeVisuals) {
        const img = buildSafeImage(url, `${t.name} screenshot`, "gallery-img");
        img.addEventListener("click", () => {
          img.classList.toggle("is-expanded");
        });
        gallery.appendChild(img);
      }
      mediaSec.appendChild(gallery);
      bodyEl.appendChild(mediaSec);
    }

    // Similar titles mini strip
    const simSec = el("section");
    simSec.appendChild(el("h3", "detail-section-title", "SIMILAR TITLES"));
    const simGrid = el("div", "similar-mini-grid");
    simGrid.appendChild(el("p", "detail-text", "유사 게임 불러오는 중..."));
    simSec.appendChild(simGrid);
    bodyEl.appendChild(simSec);

    try {
      const simData = await fetchJson(`/api/v1/titles/${encodeURIComponent(appid)}/similar?limit=6`, {
        signal: controller.signal,
      });
      if (state.modalSeq !== seq) {
        return;
      }
      clearNode(simGrid);
      const simHits = simData.hits || [];
      if (!simHits.length) {
        simGrid.appendChild(el("p", "detail-text", "아직 연결된 유사 게임이 없습니다."));
      } else {
        for (const hit of simHits) {
          const st = hit.title;
          const btn = el("button", "similar-mini-card");
          btn.type = "button";
          btn.appendChild(el("strong", "", st.name_ko || st.name));
          const pInfo = formatPrice(st);
          btn.appendChild(el("span", "field-label", pInfo.text));
          btn.addEventListener("click", () => openTitleModal(st.appid));
          simGrid.appendChild(btn);
        }
      }
    } catch (simErr) {
      if (simErr.name === "AbortError" || state.modalSeq !== seq) {
        return;
      }
      clearNode(simGrid);
      simGrid.appendChild(el("p", "detail-text", "유사 게임을 불러오지 못했습니다."));
    }
  } catch (err) {
    if (err.name === "AbortError" || state.modalSeq !== seq) {
      return;
    }
    clearNode(bodyEl);
    bodyEl.appendChild(el("div", "error-banner", err.message || "상세 정보를 불러오지 못했습니다."));
  } finally {
    if (state.modalSeq === seq) {
      state.modalAbort = null;
    }
  }
}

function wireEvents() {
  document.getElementById("search-form").addEventListener("submit", (event) => {
    event.preventDefault();
    runSearch({ resetOffset: true });
  });

  const toggleBtn = document.getElementById("toggle-multimodal-btn");
  const mmPanel = document.getElementById("multimodal-panel");
  toggleBtn.addEventListener("click", () => {
    const nowHidden = mmPanel.classList.toggle("is-hidden");
    toggleBtn.setAttribute("aria-expanded", nowHidden ? "false" : "true");
  });

  document.getElementById("exit-similar-btn").addEventListener("click", () => {
    runSearch({ resetOffset: false });
  });

  document.getElementById("prev-page-btn").addEventListener("click", () => {
    if (state.offset >= PAGE_SIZE) {
      runSearch({ targetOffset: state.offset - PAGE_SIZE });
    }
  });

  document.getElementById("next-page-btn").addEventListener("click", () => {
    if (state.offset + PAGE_SIZE < state.total) {
      runSearch({ targetOffset: state.offset + PAGE_SIZE });
    }
  });

  const dialog = document.getElementById("detail-dialog");
  document.getElementById("close-modal-btn").addEventListener("click", () => {
    dialog.close();
  });
  dialog.addEventListener("close", () => {
    if (state.modalAbort) {
      state.modalAbort.abort();
      state.modalAbort = null;
    }
    state.modalSeq += 1;
  });
  dialog.addEventListener("click", (event) => {
    if (event.target === dialog) {
      dialog.close();
    }
  });
}

document.addEventListener("DOMContentLoaded", () => {
  wireEvents();
  loadCatalogStats();
  runSearch({ resetOffset: true });
});
