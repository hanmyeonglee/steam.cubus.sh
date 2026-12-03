/**
 * Strict-CSP vanilla ES module UI for steam.cubus.sh.
 * Uses DOM creation helpers, external CSS classes, and addEventListener exclusively.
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
    return { text: "무료 (Free)", free: true };
  }
  if (title.price_cents === null || title.price_cents === undefined) {
    return { text: "가격 미정", free: false };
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

function parseOptionalNumber(inputEl, { integer = false } = {}) {
  const raw = inputEl.value.trim();
  if (!raw) {
    return null;
  }
  const parsed = Number(raw);
  if (!Number.isFinite(parsed) || parsed < 0) {
    return null;
  }
  return integer ? Math.trunc(parsed) : parsed;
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

  const rawTags = document.getElementById("filter-tags").value;
  const tags = rawTags
    .split(",")
    .map((part) => part.trim())
    .filter(Boolean);

  const maxPriceUsd = parseOptionalNumber(document.getElementById("filter-max-price"));
  const maxPriceCents = maxPriceUsd !== null ? Math.round(maxPriceUsd * 100) : null;

  const filters = {
    tags,
    has_korean_subtitles: document.getElementById("filter-korean-sub").checked ? true : null,
    has_korean_audio: document.getElementById("filter-korean-audio").checked ? true : null,
    is_free: document.getElementById("filter-is-free").checked ? true : null,
    deck_verified: document.getElementById("filter-deck-verified").checked ? true : null,
    has_demo: document.getElementById("filter-has-demo").checked ? true : null,
    has_ost: document.getElementById("filter-has-ost").checked ? true : null,
    exclude_early_access: document.getElementById("filter-exclude-ea").checked,
    exclude_coming_soon: document.getElementById("filter-exclude-soon").checked,
    max_price_cents: maxPriceCents,
    min_positive_pct: parseOptionalNumber(document.getElementById("filter-min-positive"), { integer: true }),
    min_playtime_hours: parseOptionalNumber(document.getElementById("filter-min-playtime")),
    max_playtime_hours: parseOptionalNumber(document.getElementById("filter-max-playtime")),
    min_reviews: parseOptionalNumber(document.getElementById("filter-min-reviews"), { integer: true }),
    max_reviews: parseOptionalNumber(document.getElementById("filter-max-reviews"), { integer: true }),
  };

  return {
    text_query: textQuery,
    visual_query: visualQuery,
    audio_query: audioQuery,
    filters,
    limit: PAGE_SIZE,
    offset,
  };
}

function updateProgressBar(barId, textId, current, total) {
  const bar = document.getElementById(barId);
  const label = document.getElementById(textId);
  const safeTotal = Math.max(0, Number(total || 0));
  const safeCurrent = Math.max(0, Number(current || 0));
  const pct = safeTotal > 0 ? Math.min(100, Math.round((safeCurrent / safeTotal) * 100)) : 0;
  bar.max = 100;
  bar.value = pct;
  label.textContent = `${formatNumber(safeCurrent)} / ${formatNumber(safeTotal)} (${pct}%)`;
}

async function loadCatalogStats() {
  const badge = document.getElementById("status-badge");
  try {
    const stats = await fetchJson("/api/v1/stats");
    const total = stats.total_titles || 0;
    const detailsBase = stats.details_synced || total;

    updateProgressBar("stat-details-bar", "stat-details-text", stats.details_synced, total);
    updateProgressBar("stat-text-bar", "stat-text-text", stats.text_embedded, detailsBase);
    updateProgressBar("stat-visual-bar", "stat-visual-text", stats.visual_embedded_titles, detailsBase);
    updateProgressBar("stat-audio-bar", "stat-audio-text", stats.audio_embedded, detailsBase);

    const crawlerPhase = stats.crawler ? stats.crawler.phase : "idle";
    const embedChannel = stats.embedder && stats.embedder.active_channel;
    badge.classList.remove("status-ok", "status-busy", "status-idle");
    if (embedChannel) {
      badge.textContent = `임베딩 중 (${embedChannel}) · 총 ${formatNumber(total)}개`;
      badge.classList.add("status-busy");
    } else if (crawlerPhase && crawlerPhase !== "idle" && crawlerPhase !== "paused") {
      badge.textContent = `수집 중 (${crawlerPhase}) · 총 ${formatNumber(total)}개`;
      badge.classList.add("status-busy");
    } else {
      badge.textContent = `준비 완료 · 총 ${formatNumber(total)}개 타이틀`;
      badge.classList.add("status-ok");
    }

    const footer = document.getElementById("footer-stats-summary");
    footer.textContent = `리뷰 ${formatNumber(stats.reviews_count)} · 태그 ${formatNumber(stats.tags_count)} · 비주얼 프레임 ${formatNumber(stats.visual_embedded_frames)}`;
  } catch {
    badge.textContent = "통계 로드 실패";
  }
}

function buildSafeImage(url, alt, className) {
  const safe = sanitizeImageUrl(url);
  if (!safe) {
    return el("div", "card-thumb-fallback", "No Preview");
  }
  const img = el("img", className);
  img.src = safe;
  img.alt = alt;
  img.loading = "lazy";
  img.decoding = "async";
  img.referrerPolicy = "no-referrer";
  img.addEventListener("error", () => {
    const fallback = el("div", "card-thumb-fallback", "Image Unavailable");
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
  const titleWrap = el("div");
  const displayName = t.name_ko && t.name_ko !== t.name ? t.name_ko : t.name;
  titleWrap.appendChild(el("h3", "card-title", displayName));
  if (t.name_ko && t.name_ko !== t.name) {
    titleWrap.appendChild(el("p", "card-title-sub", t.name));
  }
  titleRow.appendChild(titleWrap);

  const priceInfo = formatPrice(t);
  titleRow.appendChild(el("span", `price-tag${priceInfo.free ? " is-free" : ""}`, priceInfo.text));
  body.appendChild(titleRow);

  const desc = t.short_description_ko || t.short_description || "";
  if (desc) {
    body.appendChild(el("p", "card-desc", desc));
  }

  // Review + playtime metrics
  const statsRow = el("div", "card-stats");
  if (t.review_positive_pct !== null && t.review_positive_pct !== undefined) {
    const revClass =
      t.review_positive_pct >= 80
        ? "badge badge-green"
        : t.review_positive_pct >= 60
          ? "badge badge-amber"
          : "badge badge-red";
    statsRow.appendChild(
      el("span", revClass, `긍정 ${t.review_positive_pct}% (${formatNumber(t.reviews_total)})`)
    );
  } else {
    statsRow.appendChild(el("span", "badge", `리뷰 ${formatNumber(t.reviews_total)}`));
  }

  const playtimeText = formatPlaytime(t.median_playtime_minutes);
  if (playtimeText) {
    statsRow.appendChild(el("span", "badge", `중앙 플레이 ${playtimeText}`));
  }
  body.appendChild(statsRow);

  // Feature & localization badges
  const badges = el("div", "badge-row");
  if (t.has_korean_audio) {
    badges.appendChild(el("span", "badge badge-accent", "한국어 음성"));
  } else if (t.has_korean_subtitles) {
    badges.appendChild(el("span", "badge badge-accent", "한국어 자막"));
  }
  if (t.deck_category === "verified") {
    badges.appendChild(el("span", "badge badge-green", "Deck 호환"));
  }
  if (t.has_demo) {
    badges.appendChild(el("span", "badge", "Demo"));
  }
  if (t.has_ost) {
    badges.appendChild(el("span", "badge", "OST"));
  }
  if (t.is_early_access) {
    badges.appendChild(el("span", "badge badge-amber", "Early Access"));
  }
  if (t.is_coming_soon) {
    badges.appendChild(el("span", "badge", "출시 예정"));
  }
  if (badges.childNodes.length > 0) {
    body.appendChild(badges);
  }

  // Tags
  if (Array.isArray(t.tags) && t.tags.length > 0) {
    const tagRow = el("div", "badge-row");
    for (const tagName of t.tags.slice(0, 5)) {
      tagRow.appendChild(el("span", "badge", tagName));
    }
    body.appendChild(tagRow);
  }

  // Channel rank badges (when hybrid search ranked this card)
  const ranks = hit.channel_ranks || {};
  const rankKeys = Object.keys(ranks);
  if (rankKeys.length > 0) {
    const rankRow = el("div", "badge-row");
    for (const ch of rankKeys) {
      rankRow.appendChild(el("span", "badge badge-accent mono", `${ch.toUpperCase()} #${ranks[ch]}`));
    }
    body.appendChild(rankRow);
  }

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
      el("div", "empty-state", "조건에 맞는 Steam 게임이 없습니다. 필터를 완화하거나 다른 키워드로 검색해 보세요.")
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
  document.getElementById("results-summary").textContent = "검색 중...";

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
      `총 ${formatNumber(state.total)}개 중 ${(data.hits || []).length}개 표시`
    );
  } catch (err) {
    if (err.name === "AbortError" || state.searchSeq !== seq) {
      return;
    }
    setError(err.message || "검색 요청 중 오류가 발생했습니다.");
    document.getElementById("results-summary").textContent = "검색 실패";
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
  document.getElementById("similar-seed-label").textContent = `${titleName} (AppID ${appid}) 와 유사한 게임`;
  banner.classList.remove("is-hidden");
  document.getElementById("results-summary").textContent = "유사 게임 탐색 중...";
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
      `${titleName} 기준 유사 게임 ${hits.length}개`
    );
  } catch (err) {
    if (err.name === "AbortError" || state.searchSeq !== seq) {
      return;
    }
    setError(err.message || "유사 게임을 불러오지 못했습니다.");
    document.getElementById("results-summary").textContent = "유사 게임 탐색 실패";
  } finally {
    if (state.searchSeq === seq) {
      state.activeAbort = null;
    }
  }
}

function buildReviewPanel(details) {
  const wrapper = el("section");
  wrapper.appendChild(el("h3", "detail-section-title", "플레이어 리뷰 (Player Reviews)"));

  const tabs = [
    { key: "ko", label: `한국어 (${(details.reviews_ko || []).length})`, items: details.reviews_ko || [] },
    { key: "en", label: `English (${(details.reviews_en || []).length})`, items: details.reviews_en || [] },
    { key: "neg", label: `부정적 리뷰 (${(details.reviews_negative || []).length})`, items: details.reviews_negative || [] },
  ];

  const tabBar = el("div", "review-tabs");
  const listContainer = el("div", "review-list");

  function selectTab(activeKey) {
    for (const btn of tabBar.querySelectorAll("button")) {
      btn.classList.toggle("is-active", btn.dataset.tabKey === activeKey);
    }
    clearNode(listContainer);
    const chosen = tabs.find((item) => item.key === activeKey) || tabs[0];
    if (!chosen.items.length) {
      listContainer.appendChild(el("p", "detail-text", "수집된 리뷰가 없습니다."));
      return;
    }
    for (const rev of chosen.items.slice(0, 6)) {
      const card = el("div", "review-card");
      const meta = el("div", "review-meta");
      meta.appendChild(el("span", rev.voted_up ? "badge badge-green" : "badge badge-red", rev.voted_up ? "추천" : "비추천"));
      const hours = formatPlaytime(rev.playtime_forever_min);
      if (hours) {
        meta.appendChild(el("span", "", `총 플레이 ${hours}`));
      }
      meta.appendChild(el("span", "", `도움됨 ${formatNumber(rev.votes_up)}`));
      if (rev.steam_deck) {
        meta.appendChild(el("span", "badge badge-accent", "Steam Deck"));
      }
      card.appendChild(meta);
      card.appendChild(el("p", "detail-text", rev.review_text || ""));
      listContainer.appendChild(card);
    }
  }

  for (const tab of tabs) {
    const btn = el("button", "tab-btn", tab.label);
    btn.type = "button";
    btn.dataset.tabKey = tab.key;
    btn.addEventListener("click", () => selectTab(tab.key));
    tabBar.appendChild(btn);
  }

  const initialKey = (details.reviews_ko || []).length > 0 ? "ko" : "en";
  selectTab(initialKey);

  wrapper.appendChild(tabBar);
  wrapper.appendChild(listContainer);
  return wrapper;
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

  titleEl.textContent = `AppID ${appid} 불러오는 중...`;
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
      subParts.push(`개발: ${t.developers.join(", ")}`);
    }
    if (t.release_date) {
      subParts.push(`출시: ${t.release_date}`);
    }
    subParts.push(`AppID ${t.appid}`);
    subtitleEl.textContent = subParts.join(" · ");

    clearNode(bodyEl);

    // Hero section
    const hero = el("div", "detail-hero");
    const safeHeader = sanitizeImageUrl(t.header_image_url);
    if (safeHeader) {
      hero.appendChild(buildSafeImage(safeHeader, t.name, "detail-hero-img"));
    }
    const heroInfo = el("div");
    const metaBadges = el("div", "badge-row");
    const price = formatPrice(t);
    metaBadges.appendChild(el("span", `price-tag${price.free ? " is-free" : ""}`, price.text));
    if (t.review_positive_pct !== null && t.review_positive_pct !== undefined) {
      metaBadges.appendChild(
        el("span", "badge badge-green", `긍정 ${t.review_positive_pct}% (${formatNumber(t.reviews_total)})`)
      );
    }
    const playText = formatPlaytime(t.median_playtime_minutes);
    if (playText) {
      metaBadges.appendChild(el("span", "badge", `중앙 플레이 ${playText}`));
    }
    if (t.metacritic_score) {
      metaBadges.appendChild(el("span", "badge badge-accent", `Metacritic ${t.metacritic_score}`));
    }
    if (t.deck_category && t.deck_category !== "unknown") {
      metaBadges.appendChild(el("span", "badge", `Deck: ${t.deck_category}`));
    }
    heroInfo.appendChild(metaBadges);

    const shortDesc = t.short_description_ko || t.short_description || "";
    if (shortDesc) {
      const p = el("p", "detail-text", shortDesc);
      heroInfo.appendChild(p);
    }

    const linkRow = el("div", "card-actions");
    const storeLink = el("a", "btn btn-primary btn-sm", "Steam 상점 페이지 열기");
    storeLink.href = `https://store.steampowered.com/app/${encodeURIComponent(t.appid)}/`;
    storeLink.target = "_blank";
    storeLink.rel = "noopener noreferrer";
    linkRow.appendChild(storeLink);

    const findSimBtn = el("button", "btn btn-secondary btn-sm", "유사 게임 전체 보기");
    findSimBtn.type = "button";
    findSimBtn.addEventListener("click", () => {
      dialog.close();
      runSimilarSearch(t.appid, t.name_ko || t.name);
    });
    linkRow.appendChild(findSimBtn);
    heroInfo.appendChild(linkRow);
    hero.appendChild(heroInfo);
    bodyEl.appendChild(hero);

    // Tags & Related Apps
    if (details.tags && details.tags.length > 0) {
      const tagSec = el("section");
      tagSec.appendChild(el("h3", "detail-section-title", "태그 (Tags)"));
      const row = el("div", "badge-row");
      for (const tag of details.tags.slice(0, 15)) {
        const label = tag.name_ko ? `${tag.name_ko} (${tag.name_en})` : tag.name_en;
        row.appendChild(el("span", "badge", label));
      }
      tagSec.appendChild(row);
      bodyEl.appendChild(tagSec);
    }

    if (details.related_apps && details.related_apps.length > 0) {
      const relSec = el("section");
      relSec.appendChild(el("h3", "detail-section-title", "관련 앱 (Demo / DLC / OST)"));
      const row = el("div", "badge-row");
      for (const rel of details.related_apps.slice(0, 12)) {
        row.appendChild(
          el("span", "badge badge-accent", `[${rel.app_type.toUpperCase()}] ${rel.name || rel.appid}`)
        );
      }
      relSec.appendChild(row);
      bodyEl.appendChild(relSec);
    }

    // Inline GIFs & Screenshots (exclude .mp4/.webm video animations from <img> tags)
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
      mediaSec.appendChild(el("h3", "detail-section-title", "스크린샷 & 인라인 GIF (클릭하여 확대)"));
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

    // Reviews
    bodyEl.appendChild(buildReviewPanel(details));

    // Achievements
    if (details.achievements && details.achievements.total_count > 0) {
      const achSec = el("section");
      const ach = details.achievements;
      const summaryParts = [`총 ${ach.total_count}개`];
      if (ach.avg_global_percent !== null && ach.avg_global_percent !== undefined) {
        summaryParts.push(`평균 달성률 ${ach.avg_global_percent}%`);
      }
      if (ach.rarest_global_percent !== null && ach.rarest_global_percent !== undefined) {
        summaryParts.push(`최저 ${ach.rarest_global_percent}%`);
      }
      achSec.appendChild(el("h3", "detail-section-title", `도전과제 (${summaryParts.join(" · ")})`));
      const achList = el("div", "achievement-list");
      for (const item of (ach.items || []).slice(0, 6)) {
        const card = el("div", "achievement-card");
        const pct = item.global_percent !== null && item.global_percent !== undefined
          ? ` (${item.global_percent.toFixed(1)}%)`
          : "";
        card.appendChild(el("strong", "", `${item.display_name || item.api_name}${pct}`));
        if (item.description) {
          card.appendChild(el("p", "detail-text", item.description));
        }
        achList.appendChild(card);
      }
      achSec.appendChild(achList);
      bodyEl.appendChild(achSec);
    }

    // Patch Notes
    if (details.patch_notes && details.patch_notes.length > 0) {
      const patchSec = el("section");
      patchSec.appendChild(el("h3", "detail-section-title", "최근 패치 노트 (Patch Notes)"));
      const list = el("div", "patch-list");
      for (const note of details.patch_notes.slice(0, 5)) {
        const card = el("div", "patch-card");
        const meta = el("div", "patch-meta");
        meta.appendChild(el("strong", "", note.title || "Update"));
        if (note.published_at) {
          meta.appendChild(el("span", "mono", String(note.published_at).slice(0, 10)));
        }
        card.appendChild(meta);
        if (note.contents_snippet) {
          card.appendChild(el("p", "detail-text", note.contents_snippet.slice(0, 260)));
        }
        list.appendChild(card);
      }
      patchSec.appendChild(list);
      bodyEl.appendChild(patchSec);
    }

    // Similar titles mini strip
    const simSec = el("section");
    simSec.appendChild(el("h3", "detail-section-title", "유사 게임 (Similar Titles)"));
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
          const revStr = st.review_positive_pct !== null && st.review_positive_pct !== undefined
            ? `긍정 ${st.review_positive_pct}% · 리뷰 ${formatNumber(st.reviews_total)}`
            : `리뷰 ${formatNumber(st.reviews_total)}`;
          btn.appendChild(el("span", "field-label", revStr));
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

function resetFilters() {
  document.getElementById("text-query").value = "";
  document.getElementById("visual-query").value = "";
  document.getElementById("audio-query").value = "";
  document.getElementById("filter-tags").value = "";
  document.getElementById("filter-max-price").value = "";
  document.getElementById("filter-min-positive").value = "";
  document.getElementById("filter-min-playtime").value = "";
  document.getElementById("filter-max-playtime").value = "";
  document.getElementById("filter-min-reviews").value = "";
  document.getElementById("filter-max-reviews").value = "";

  for (const id of [
    "filter-korean-sub",
    "filter-korean-audio",
    "filter-is-free",
    "filter-deck-verified",
    "filter-has-demo",
    "filter-has-ost",
    "filter-exclude-ea",
    "filter-exclude-soon",
  ]) {
    document.getElementById(id).checked = false;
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

  document.getElementById("hidden-gem-preset-btn").addEventListener("click", () => {
    document.getElementById("filter-min-reviews").value = "20";
    document.getElementById("filter-max-reviews").value = "1500";
    document.getElementById("filter-min-positive").value = "85";
    document.getElementById("filter-exclude-soon").checked = true;
    runSearch({ resetOffset: true });
  });

  document.getElementById("reset-filters-btn").addEventListener("click", () => {
    resetFilters();
    runSearch({ resetOffset: true });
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

  document.getElementById("refresh-stats-btn").addEventListener("click", () => {
    loadCatalogStats();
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
