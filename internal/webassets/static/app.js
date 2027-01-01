// Vanilla JS, no framework, no build step. Talks only to this gateway's own routes -
// never directly to wackypub.
"use strict";

const $ = (sel) => document.querySelector(sel);

const MAX_MEDIA_BYTES = 10 * 1024 * 1024;
const SCRATCHPAD_PAGE_LINES = 200;
const EXPAND_COLLAPSE_LINES = 40;
const BUSY_POLL_MS = 3000;
const MOBILE_QUERY = "(max-width: 860px)";
const PINNED_STORAGE_KEY = "wacky_web_pinned_agents";
const PUSH_ENDPOINT_KEY = "wacky_web_push_endpoint";

let agentsCache = [];
let busyAgents = {};
let busyPollTimer = null;
let busyPollInFlight = false;
let isLoggedIn = false;
let localStreamAgent = null;
let localTurns = new Map(); // job_id -> per-job local state
let waitingJobs = new Map(); // job_id (or "pending:N") -> {agentId, message, ahead, withdrawable, jobId}
let startedOrder = []; // job_ids in the order their turns started
let sendChain = Promise.resolve(); // serializes POSTs so quick sends stay in order
let localStreamHasText = false;
let localStreamSince = "";
let pinnedAgents = loadPinnedAgents();
let scratchpadIndexCache = new Map();
let scratchpadIndexInFlight = new Map();
let scratchpadTextCache = new Map();
let currentAgent = null;
let lastSeq = 0;
let loadedTurns = [];
let seenSeqs = new Set();
let historyGen = 0;
let tailModelState = null;
let streamAbort = null;
let restoreAbortControllers = [];
let activeLocalTurn = null;
let watchAbort = null;
let watchReconnectTimer = null;
let watchReconnectAttempt = 0;
let watchTurnActive = false;
let watchStreamHasText = false;
let liveWatchTurn = null;
let scratchpadOpen = false;
let currentScratchpadEntry = null;
let scratchpadOffset = 0;
let swRegistration = null;
let pushConfig = { enabled: false, vapidPublicKey: "" };
let activePushEndpoint = loadStoredPushEndpoint();

function loadStoredPushEndpoint() {
  try {
    return localStorage.getItem(PUSH_ENDPOINT_KEY) || "";
  } catch {
    return "";
  }
}

function saveStoredPushEndpoint(ep) {
  activePushEndpoint = ep || "";
  try {
    if (ep) localStorage.setItem(PUSH_ENDPOINT_KEY, ep);
    else localStorage.removeItem(PUSH_ENDPOINT_KEY);
  } catch {
    // Ignore storage errors.
  }
}

function loadPinnedAgents() {
  try {
    const raw = localStorage.getItem(PINNED_STORAGE_KEY);
    const arr = raw ? JSON.parse(raw) : [];
    return new Set(Array.isArray(arr) ? arr.filter((x) => typeof x === "string") : []);
  } catch {
    return new Set();
  }
}

function savePinnedAgents() {
  try {
    localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([...pinnedAgents]));
  } catch {
    // Ignore storage errors (e.g. private browsing).
  }
}

function togglePinAgent(id) {
  if (pinnedAgents.has(id)) {
    pinnedAgents.delete(id);
  } else {
    pinnedAgents.add(id);
  }
  savePinnedAgents();
  renderAgents(agentsCache);
}

function isMobile() {
  return window.matchMedia(MOBILE_QUERY).matches;
}

function updateScrim() {
  const show = isMobile() && ($("#app").classList.contains("mobile-sidebar-open") || scratchpadOpen);
  $("#scrim").hidden = !show;
}

function setSettingsMenu(open, restoreFocus = false) {
  const menu = $("#settings-menu");
  const btn = $("#menu-toggle");
  if (!menu || !btn) return;
  const wasOpen = !menu.hidden;
  menu.hidden = !open;
  btn.setAttribute("aria-expanded", open ? "true" : "false");
  btn.setAttribute("aria-label", open ? "Close menu" : "Open menu");
  if (open && !wasOpen) {
    const first = [...menu.querySelectorAll("button:not(:disabled)")].find((b) => !b.closest("[hidden]"));
    if (first) first.focus();
  } else if (!open && wasOpen && restoreFocus) {
    btn.focus();
  }
}

function setMobileSidebar(open) {
  $("#app").classList.toggle("mobile-sidebar-open", open);
  if (!open) setSettingsMenu(false);
  if (open && isMobile()) setScratchpadPanel(false);
  updateScrim();
}

function setScratchpadPanel(open) {
  scratchpadOpen = open;
  $("#scratchpad-panel").hidden = !open;
  $("#toggle-scratchpad").setAttribute("aria-expanded", open ? "true" : "false");
  if (open && isMobile()) {
    $("#app").classList.remove("mobile-sidebar-open");
  }
  updateScrim();
}

function showLoading(msg) {
  $("#loading-text").textContent = msg;
  $("#loading").hidden = false;
  $("#login").hidden = true;
  $("#app").hidden = true;
}

function showLogin() {
  if (streamAbort) streamAbort.abort();
  stopSessionWatch();
  clearLiveWatchTurn();
  setSettingsMenu(false);
  isLoggedIn = false;
  stopBusyPolling();
  busyAgents = {};
  scratchpadIndexCache.clear();
  scratchpadIndexInFlight.clear();
  scratchpadTextCache.clear();
  localStreamAgent = null;
  localStreamHasText = false;
  localStreamSince = "";
  activeLocalTurn = null;
  watchTurnActive = false;
  watchStreamHasText = false;
  updateBusyUI();
  $("#loading").hidden = true;
  $("#app").hidden = true;
  $("#login").hidden = false;
  $("#token").focus();
}

function showApp() {
  $("#loading").hidden = true;
  $("#login").hidden = true;
  $("#app").hidden = false;
}

async function loadAgents() {
  let res;
  try {
    res = await fetch("/api/agents", { credentials: "same-origin" });
  } catch (err) {
    showLoading("Could not reach the server: " + err.message);
    return;
  }
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    showLoading("Listing agents failed (" + res.status + ")");
    return;
  }
  agentsCache = await res.json();
  showApp();
  renderAgents(agentsCache);
  startBusyPolling();
  loadExternalLinks();
  initNotifications();

  const requestedAgent = consumeRequestedAgent();
  if (requestedAgent && agentsCache.some((a) => a.id === requestedAgent)) {
    openAgent(requestedAgent);
    return;
  }

  if (!currentAgent && agentsCache.length > 0) {
    if (isMobile()) {
      setMobileSidebar(true);
    } else {
      const first = agentsCache.find((a) => pinnedAgents.has(a.id)) || agentsCache[0];
      openAgent(first.id);
    }
  }
}

function consumeRequestedAgent() {
  try {
    const params = new URLSearchParams(window.location.search);
    const id = params.get("agent");
    if (id) {
      const clean = new URL(window.location.href);
      clean.searchParams.delete("agent");
      window.history.replaceState({}, "", clean.pathname + clean.search + clean.hash);
      return id;
    }
  } catch {
    // Ignore URL errors.
  }
  return null;
}

async function loadExternalLinks() {
  const nav = $("#external-links");
  const ul = $("#external-links-list");
  let res;
  try {
    res = await fetch("/api/links", { credentials: "same-origin" });
  } catch {
    nav.hidden = true;
    return;
  }
  if (!res.ok) {
    nav.hidden = true;
    return;
  }
  const links = await res.json();
  ul.replaceChildren();
  let shown = 0;
  for (const item of links) {
    if (!item || typeof item.url !== "string" || typeof item.label !== "string") continue;
    if (!item.url.startsWith("http://") && !item.url.startsWith("https://")) continue;
    const li = document.createElement("li");
    const a = document.createElement("a");
    a.className = "nav-link";
    a.href = item.url;
    a.textContent = item.label;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    li.appendChild(a);
    ul.appendChild(li);
    shown++;
  }
  nav.hidden = shown === 0;
}

function makePinIcon(pinned) {
  const tpl = $("#pin-icon-tpl");
  const svg = tpl.content.firstElementChild.cloneNode(true);
  svg.setAttribute("fill", pinned ? "currentColor" : "none");
  return svg;
}

function isAgentBusy(id) {
  if (!id) return false;
  return Object.prototype.hasOwnProperty.call(busyAgents, id) || localStreamAgent === id;
}

function busySinceFor(id) {
  if (Object.prototype.hasOwnProperty.call(busyAgents, id) && busyAgents[id] && busyAgents[id].since) {
    return busyAgents[id].since;
  }
  if (localStreamAgent === id && localStreamSince) {
    return localStreamSince;
  }
  return "";
}

const CASUAL_TIME_CUTOFF_MS = 10 * 60 * 60 * 1000;
let casualTimeTimer = null;
let casualTooltipEl = null;
let casualTooltipOwner = null;
let casualTooltipListeners = false;

// Shared by casual timestamps and the Busy tooltip. Zero units are omitted.
function formatDurationWords(deltaMs) {
  if (!Number.isFinite(deltaMs) || deltaMs <= 0) return "just now";
  const secs = Math.floor(deltaMs / 1000);
  if (secs < 60) return secs + "s";
  const mins = Math.floor(secs / 60);
  if (mins < 60) {
    const rem = secs % 60;
    return mins + "m" + (rem > 0 ? " " + rem + "s" : "");
  }
  const hrs = Math.floor(mins / 60);
  const rem = mins % 60;
  return hrs + "h" + (rem > 0 ? " " + rem + "m" : "");
}

function ordinaryDateTimeText(timestamp, timeZone, locale) {
  const date = new Date(timestamp);
  if (!Number.isFinite(date.getTime())) return "";
  return date.toLocaleString(locale || undefined, timeZone ? { timeZone } : undefined);
}

function casualTimeTooltipText(timestamp, now = Date.now(), timeZone, locale) {
  if (!Number.isFinite(timestamp)) return "";
  if (now - timestamp >= CASUAL_TIME_CUTOFF_MS) {
    return ordinaryDateTimeText(timestamp, timeZone, locale);
  }
  const words = formatDurationWords(now - timestamp);
  return words === "just now" ? words : words + " ago";
}

function formatBusyTooltip(sinceISO) {
  if (!sinceISO) return "Busy";
  const ts = Date.parse(sinceISO);
  if (!Number.isFinite(ts)) return "Busy";
  const delta = Date.now() - ts;
  if (delta < 5000) return "Busy";
  return "Busy for " + formatDurationWords(delta);
}

function casualSelectionActive(el) {
  let selection = null;
  if (typeof window.getSelection === "function") selection = window.getSelection();
  if (!selection && typeof document.getSelection === "function") selection = document.getSelection();
  if (!selection || selection.isCollapsed) return false;
  if (typeof selection.containsNode === "function") return selection.containsNode(el, true);
  if (selection.rangeCount > 0 && typeof selection.getRangeAt === "function") {
    const range = selection.getRangeAt(0);
    if (range && typeof range.intersectsNode === "function") return range.intersectsNode(el);
  }
  return typeof selection.toString === "function" && selection.toString().length > 0;
}

function casualEventInsideTimestamp(target) {
  let node = target;
  while (node) {
    if (node.nodeType === 1 && node.classList && node.classList.contains("casual-time")) return true;
    node = node.parentNode;
  }
  return false;
}

function handleCasualOutsideClick(event) {
  if (casualEventInsideTimestamp(event.target) || event.target === casualTooltipEl) return;
  for (const el of document.querySelectorAll(".casual-time")) {
    el.setAttribute("data-pinned", "false");
    setCasualOpen(el, false);
  }
}

function ensureCasualTooltipListeners() {
  if (casualTooltipListeners) return;
  casualTooltipListeners = true;
  const reposition = () => {
    if (!casualTooltipOwner || !casualTooltipEl || casualTooltipEl.hidden) return;
    if (!casualTooltipOwner.isConnected) hideCasualTooltip();
    else positionCasualTooltip(casualTooltipOwner, casualTooltipEl);
  };
  window.addEventListener("resize", reposition);
  window.addEventListener("scroll", reposition, true);
  document.body.addEventListener("click", handleCasualOutsideClick);
}

function ensureCasualTooltip() {
  if (casualTooltipEl) return casualTooltipEl;
  casualTooltipEl = document.createElement("div");
  casualTooltipEl.id = "casual-time-tooltip";
  casualTooltipEl.className = "casual-time-tooltip";
  casualTooltipEl.setAttribute("role", "tooltip");
  casualTooltipEl.hidden = true;
  document.body.appendChild(casualTooltipEl);
  ensureCasualTooltipListeners();
  return casualTooltipEl;
}

function hideCasualTooltip() {
  if (!casualTooltipEl) return;
  const owner = casualTooltipOwner;
  if (owner) {
    owner.removeAttribute("aria-describedby");
    owner.setAttribute("data-open", "false");
    owner.setAttribute("aria-expanded", "false");
  }
  casualTooltipOwner = null;
  casualTooltipEl.hidden = true;
}

function positionCasualTooltip(el, tip) {
  if (!el || !tip) return;
  if (!el.isConnected) {
    hideCasualTooltip();
    return;
  }
  const margin = 8;
  const viewportWidth = window.innerWidth || (document.documentElement && document.documentElement.clientWidth) || 390;
  const viewportHeight = window.innerHeight || (document.documentElement && document.documentElement.clientHeight) || 800;
  const maxWidth = Math.max(0, viewportWidth - margin * 2);
  tip.style.maxWidth = maxWidth + "px";
  const ownerRect = typeof el.getBoundingClientRect === "function"
    ? el.getBoundingClientRect()
    : { left: 0, right: 0, top: 0, bottom: 0, width: 0, height: 0 };
  const tipRect = typeof tip.getBoundingClientRect === "function"
    ? tip.getBoundingClientRect()
    : { width: 0, height: 0 };
  const estimatedWidth = tipRect.width || Math.min(maxWidth, Math.max(120, (tip.textContent || "").length * 7 + 16));
  const width = Math.min(estimatedWidth, maxWidth);
  const height = tipRect.height || 32;
  let left = ownerRect.left;
  let top = ownerRect.bottom + 4;
  if (left + width > viewportWidth - margin) left = viewportWidth - margin - width;
  if (left < margin) left = margin;
  if (top + height > viewportHeight - margin) top = ownerRect.top - height - 4;
  if (top < margin) top = margin;
  tip.style.left = left + "px";
  tip.style.top = top + "px";
}

function showCasualTooltip(el) {
  const tip = ensureCasualTooltip();
  if (casualTooltipOwner && casualTooltipOwner !== el) casualTooltipOwner.removeAttribute("aria-describedby");
  casualTooltipOwner = el;
  tip.textContent = el.getAttribute("data-tooltip") || "";
  tip.hidden = false;
  el.setAttribute("aria-describedby", tip.id);
  positionCasualTooltip(el, tip);
}

function setCasualOpen(el, open) {
  el.setAttribute("data-open", open ? "true" : "false");
  el.setAttribute("aria-expanded", open ? "true" : "false");
  if (open) showCasualTooltip(el);
  else if (casualTooltipOwner === el) hideCasualTooltip();
}

function toggleCasualTime(el) {
  if (casualSelectionActive(el)) {
    for (const other of document.querySelectorAll(".casual-time")) {
      other.setAttribute("data-pinned", "false");
      setCasualOpen(other, false);
    }
    return;
  }
  const pinned = el.getAttribute("data-pinned") === "true";
  for (const other of document.querySelectorAll(".casual-time")) {
    if (other === el) continue;
    other.setAttribute("data-pinned", "false");
    setCasualOpen(other, false);
  }
  el.setAttribute("data-pinned", pinned ? "false" : "true");
  setCasualOpen(el, !pinned);
}

function ensureCasualTimeTicker() {
  if (casualTimeTimer !== null) return casualTimeTimer;
  casualTimeTimer = setInterval(() => {
    if (!document.hidden) updateCasualTimes();
  }, 1000);
  return casualTimeTimer;
}

function updateCasualTimes() {
  const now = Date.now();
  for (const el of document.querySelectorAll(".casual-time")) {
    const timestamp = Number(el.getAttribute("data-timestamp"));
    const tooltip = casualTimeTooltipText(timestamp, now);
    el.setAttribute("data-tooltip", tooltip);
    el.setAttribute("aria-label", el.textContent + " — " + tooltip);
  }
  if (casualTooltipOwner && casualTooltipEl && !casualTooltipEl.hidden) {
    if (!casualTooltipOwner.isConnected) hideCasualTooltip();
    else {
      casualTooltipEl.textContent = casualTooltipOwner.getAttribute("data-tooltip") || "";
      positionCasualTooltip(casualTooltipOwner, casualTooltipEl);
    }
  }
}

function makeCasualTime(original, timestamp, now = Date.now()) {
  const el = document.createElement("span");
  el.className = "casual-time";
  el.setAttribute("role", "button");
  el.setAttribute("tabindex", "0");
  el.setAttribute("data-timestamp", String(timestamp));
  el.setAttribute("data-open", "false");
  el.setAttribute("data-pinned", "false");
  el.setAttribute("aria-expanded", "false");
  const tooltip = casualTimeTooltipText(timestamp, now);
  el.setAttribute("data-tooltip", tooltip);
  el.setAttribute("aria-label", original + " — " + tooltip);
  el.appendChild(document.createTextNode(original));

  el.addEventListener("mouseenter", () => {
    if (!casualSelectionActive(el) && el.getAttribute("data-pinned") !== "true") setCasualOpen(el, true);
  });
  el.addEventListener("mouseleave", () => {
    if (el.getAttribute("data-pinned") !== "true") setCasualOpen(el, false);
  });
  el.addEventListener("focus", () => {
    if (!casualSelectionActive(el)) setCasualOpen(el, true);
  });
  el.addEventListener("blur", () => {
    if (el.getAttribute("data-pinned") !== "true") setCasualOpen(el, false);
  });
  el.addEventListener("click", () => toggleCasualTime(el));
  el.addEventListener("keydown", (event) => {
    if (event.key === "Escape") {
      el.setAttribute("data-pinned", "false");
      setCasualOpen(el, false);
      return;
    }
    if (event.key === "Enter" || event.key === " " || event.key === "Spacebar") {
      if (event.preventDefault) event.preventDefault();
      toggleCasualTime(el);
    }
  });
  ensureCasualTimeTicker();
  return el;
}

function parseDateCandidate(candidate) {
  const text = String(candidate || "").trim();
  if (!text) return null;
  const months = { jan: 1, feb: 2, mar: 3, apr: 4, may: 5, jun: 6, jul: 7, aug: 8, sep: 9, oct: 10, nov: 11, dec: 12 };
  const validDay = (year, month, day) => {
    const check = new Date(Date.UTC(year, month - 1, day));
    return check.getUTCFullYear() === year && check.getUTCMonth() === month - 1 && check.getUTCDate() === day;
  };

  const iso = text.match(/^(\d{4})-(\d{2})-(\d{2})(?:[T ]|$)/);
  if (iso && !validDay(Number(iso[1]), Number(iso[2]), Number(iso[3]))) return null;

  const current = text.match(/^[A-Za-z]{3}\s+([A-Za-z]{3})\s+(\d{1,2})\s+(\d{1,2}):(\d{2}):(\d{2})\s+(AM|PM)\s+([A-Za-z]{2,5})\s+(\d{4})$/i);
  if (current) {
    const month = months[current[1].toLowerCase()];
    const day = Number(current[2]);
    const hour = Number(current[3]);
    const minute = Number(current[4]);
    const second = Number(current[5]);
    const year = Number(current[8]);
    if (!month || !validDay(year, month, day) || hour < 1 || hour > 12 || minute > 59 || second > 59) return null;
    const zone = current[7].toUpperCase();
    const offsets = { UTC: 0, GMT: 0, MST: -420, MDT: -360, PST: -480, PDT: -420, CST: -360, CDT: -300, EST: -300, EDT: -240 };
    if (Object.prototype.hasOwnProperty.call(offsets, zone)) {
      const hour24 = (hour % 12) + (current[6].toUpperCase() === "PM" ? 12 : 0);
      return Date.UTC(year, month - 1, day, hour24, minute, second) - offsets[zone] * 60000;
    }
  }

  const rfc = text.match(/^[A-Za-z]{3},?\s+(\d{1,2})\s+([A-Za-z]{3})\s+(\d{4})\s+(\d{2}):(\d{2}):(\d{2})\s+(UTC|GMT|[+-]\d{4})$/i);
  if (rfc) {
    const day = Number(rfc[1]);
    const month = months[rfc[2].toLowerCase()];
    const year = Number(rfc[3]);
    if (!month || !validDay(year, month, day) || Number(rfc[4]) > 23 || Number(rfc[5]) > 59 || Number(rfc[6]) > 59) return null;
  }

  const timestamp = Date.parse(text);
  return Number.isFinite(timestamp) ? timestamp : null;
}

function findDateTimes(text) {
  const src = String(text || "");
  const candidates = [];
  const add = (index, original) => {
    const timestamp = parseDateCandidate(original);
    if (timestamp !== null) candidates.push({ index, length: original.length, timestamp });
  };
  let match;

  const currentRe = /\[Current datetime:\s*([^\]\n]+?)\s*\]/gi;
  while ((match = currentRe.exec(src)) !== null) {
    const original = match[1];
    add(match.index + match[0].indexOf(original), original);
  }

  const isoRe = /\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d{1,3})?)?(?:\s?(?:Z|UTC|GMT|[+-]\d{2}:?\d{2}))?(?![A-Za-z0-9])/gi;
  while ((match = isoRe.exec(src)) !== null) add(match.index, match[0]);

  const namedRe = /\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{1,2}\s+\d{1,2}:\d{2}:\d{2}\s+(?:AM|PM)\s+[A-Za-z]{2,5}\s+\d{4}\b/gi;
  while ((match = namedRe.exec(src)) !== null) add(match.index, match[0]);

  const rfcRe = /\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun),?\s+\d{1,2}\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{4}\s+\d{2}:\d{2}:\d{2}\s+(?:UTC|GMT|[+-]\d{4})\b/gi;
  while ((match = rfcRe.exec(src)) !== null) add(match.index, match[0]);

  candidates.sort((a, b) => a.index - b.index);
  const result = [];
  let end = -1;
  for (const candidate of candidates) {
    if (candidate.index < end) continue;
    result.push(candidate);
    end = candidate.index + candidate.length;
  }
  return result;
}

function appendTextWithCasualTimes(parent, text) {
  const src = String(text || "");
  if (!src) return;
  const matches = findDateTimes(src);
  if (matches.length === 0) {
    parent.appendChild(document.createTextNode(src));
    return;
  }
  let last = 0;
  for (const match of matches) {
    if (match.index > last) parent.appendChild(document.createTextNode(src.slice(last, match.index)));
    parent.appendChild(makeCasualTime(src.slice(match.index, match.index + match.length), match.timestamp));
    last = match.index + match.length;
  }
  if (last < src.length) parent.appendChild(document.createTextNode(src.slice(last)));
}
function applyRowBusyState(row, agentInfo) {
  const id = row.dataset.agentId;
  const dot = row.querySelector(".status-dot");
  const busy = isAgentBusy(id);
  const configured = !!(agentInfo && agentInfo.runtimeValid);
  if (dot) {
    dot.classList.toggle("ok", configured);
    dot.classList.toggle("busy", busy);
  }
  if (busy) {
    const tip = formatBusyTooltip(busySinceFor(id));
    row.title = tip;
    if (dot) dot.title = tip;
  } else {
    row.removeAttribute("title");
    if (dot) dot.title = configured ? "Runtime configured" : "No runtime.json";
  }
}

function isNearTranscriptBottom() {
  const el = $("#transcript-scroll");
  if (!el) return true;
  return el.scrollHeight - el.scrollTop - el.clientHeight < 64;
}

function shouldShowTypingIndicator() {
  if (!currentAgent) return false;
  // While the page-sent local bubble is still active, hide dots once live text
  // arrives. After the first stored model turn retires the local bubble, watch
  // state drives live rendering and dots until the turn finishes (without
  // treating localStreamAgent itself as busy once watchTurnActive is false).
  const localLive = localStreamAgent === currentAgent && !(activeLocalTurn && activeLocalTurn.superseded);
  if (localLive) {
    return !localStreamHasText;
  }
  if (watchStreamHasText) {
    return false;
  }
  return watchTurnActive || Object.prototype.hasOwnProperty.call(busyAgents, currentAgent);
}

function updateTypingIndicator() {
  const ul = $("#transcript");
  if (!ul) return;
  let el = $("#typing-indicator");
  if (!shouldShowTypingIndicator()) {
    if (el) el.remove();
    return;
  }
  const nearBottom = isNearTranscriptBottom();
  const isNew = !el;
  if (!el) {
    el = document.createElement("li");
    el.id = "typing-indicator";
    el.className = "turn-model typing-indicator";
    el.setAttribute("role", "status");

    const wrap = document.createElement("div");
    wrap.className = "typing-dots";
    wrap.setAttribute("aria-hidden", "true");
    for (let i = 0; i < 3; i++) {
      const d = document.createElement("span");
      d.className = "typing-dot";
      wrap.appendChild(d);
    }
    const label = document.createElement("span");
    label.className = "typing-label";
    label.textContent = "working…";
    wrap.appendChild(label);
    el.appendChild(wrap);
  }
  el.setAttribute("aria-label", currentAgent + " is working");
  if (ul.lastElementChild !== el) {
    ul.appendChild(el);
  }
  if (isNew && nearBottom) {
    scrollTranscriptToBottom();
  }
}

function updateBusyUI() {
  const byId = new Map(agentsCache.map((a) => [a.id, a]));
  for (const row of document.querySelectorAll("#pinned-list .agent-row, #agent-list .agent-row")) {
    applyRowBusyState(row, byId.get(row.dataset.agentId));
  }
  const topDot = $("#topbar-busy-dot");
  if (topDot) {
    const busy = !!(currentAgent && isAgentBusy(currentAgent));
    const info = currentAgent ? byId.get(currentAgent) : null;
    topDot.hidden = !busy;
    topDot.classList.toggle("ok", !!(info && info.runtimeValid));
    topDot.classList.toggle("busy", busy);
    if (busy) {
      topDot.title = formatBusyTooltip(busySinceFor(currentAgent));
    } else {
      topDot.removeAttribute("title");
    }
  }
  updateTypingIndicator();
}

async function pollBusy() {
  if (!isLoggedIn || document.hidden || busyPollInFlight) return;
  busyPollInFlight = true;
  try {
    const res = await fetch("/api/agents/busy", { credentials: "same-origin" });
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok) return;
    const data = await res.json();
    const nextBusy = data && data.busy && typeof data.busy === "object" ? data.busy : {};
    const watched = currentAgent;
    const prevServerBusy = !!(watched && Object.prototype.hasOwnProperty.call(busyAgents, watched));
    const nextServerBusy = !!(watched && Object.prototype.hasOwnProperty.call(nextBusy, watched));
    busyAgents = nextBusy;
    updateComposer();
    if (watched && prevServerBusy && !nextServerBusy) {
      // Lock released: clear any lingering in-flight watch typing state (e.g. cancelled/errored external turn).
      watchTurnActive = false;
      clearLiveWatchTurn();
    }
    updateBusyUI();
  } catch {
    // Transient network error: keep current UI state until next poll.
  } finally {
    busyPollInFlight = false;
  }
}

function stopBusyPolling() {
  if (busyPollTimer !== null) {
    clearInterval(busyPollTimer);
    busyPollTimer = null;
  }
}

function startBusyPolling() {
  isLoggedIn = true;
  stopBusyPolling();
  if (document.hidden) return;
  pollBusy();
  busyPollTimer = setInterval(pollBusy, BUSY_POLL_MS);
}

document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    stopBusyPolling();
    stopSessionWatch();
  } else if (isLoggedIn) {
    startBusyPolling();
    if (currentAgent) {
      startSessionWatch(currentAgent);
    }
  }
});

window.addEventListener("pagehide", () => {
  stopSessionWatch();
});

function buildAgentRow(a) {
  const pinned = pinnedAgents.has(a.id);
  const li = document.createElement("li");
  li.className = "agent-row" + (a.id === currentAgent ? " active" : "");
  li.dataset.agentId = a.id;

  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "nav-item-btn";

  const left = document.createElement("span");
  left.className = "agent-row-main";
  const dot = document.createElement("span");
  dot.className = "status-dot" + (a.runtimeValid ? " ok" : "");
  dot.title = a.runtimeValid ? "Runtime configured" : "No runtime.json";
  const name = document.createElement("span");
  name.className = "agent-name";
  name.textContent = a.id;
  left.appendChild(dot);
  left.appendChild(name);

  const turns = document.createElement("span");
  turns.className = "agent-turns";
  turns.textContent = String(a.sessionTurns || 0);

  btn.appendChild(left);
  btn.appendChild(turns);
  btn.addEventListener("click", () => openAgent(a.id));

  const pinBtn = document.createElement("button");
  pinBtn.type = "button";
  pinBtn.className = "pin-btn" + (pinned ? " pinned" : "");
  pinBtn.setAttribute("aria-label", (pinned ? "Unpin " : "Pin ") + a.id);
  pinBtn.title = pinned ? "Unpin" : "Pin";
  pinBtn.appendChild(makePinIcon(pinned));
  pinBtn.addEventListener("click", (e) => {
    e.stopPropagation();
    togglePinAgent(a.id);
  });

  li.appendChild(btn);
  li.appendChild(pinBtn);
  applyRowBusyState(li, a);
  return li;
}

function renderAgents(agents) {
  const pinnedSection = $("#pinned-section");
  const pinnedList = $("#pinned-list");
  const list = $("#agent-list");
  pinnedList.replaceChildren();
  list.replaceChildren();

  const pinned = [];
  const rest = [];
  for (const a of agents) {
    if (pinnedAgents.has(a.id)) pinned.push(a);
    else rest.push(a);
  }

  for (const a of pinned) pinnedList.appendChild(buildAgentRow(a));
  pinnedSection.hidden = pinned.length === 0;

  for (const a of rest) list.appendChild(buildAgentRow(a));
  if (agents.length === 0) {
    const li = document.createElement("li");
    li.className = "sp-empty";
    li.textContent = "No agents in workspace.";
    list.appendChild(li);
  }
}

function highlightActiveAgent() {
  for (const row of document.querySelectorAll("#pinned-list .agent-row, #agent-list .agent-row")) {
    row.classList.toggle("active", row.dataset.agentId === currentAgent);
  }
}

function formatAgentMeta(info) {
  if (!info) return "";
  const n = info.sessionTurns || 0;
  return n + " turn" + (n === 1 ? "" : "s") + (info.skills && info.skills.length ? " · " + info.skills.length + " skills" : "");
}

function updateAgentTurnCount(agentId, count) {
  if (!agentId || typeof count !== "number" || count < 0) return;
  const info = agentsCache.find((a) => a.id === agentId);
  if (info) {
    info.sessionTurns = count;
  }
  for (const row of document.querySelectorAll("#pinned-list .agent-row, #agent-list .agent-row")) {
    if (row.dataset.agentId === agentId) {
      const badge = row.querySelector(".agent-turns");
      if (badge) badge.textContent = String(count);
    }
  }
  if (currentAgent === agentId) {
    $("#chat-agent-meta").textContent = info
      ? formatAgentMeta(info)
      : count + " turn" + (count === 1 ? "" : "s");
  }
}

// restoreWaitingJobs draws waiting messages into the waiting block
// (never the transcript) so a stored turn cannot remove them. A job
// that later starts moves into the transcript like a page-sent one.
async function restoreWaitingJobs(id, gen, signal) {
  try {
    const res = await fetch("/api/agents/" + encodeURIComponent(id) + "/turns/waiting", { credentials: "same-origin" });
    if (!res.ok) return;
    const body = await res.json();
    if (currentAgent !== id || historyGen !== gen) return;
    for (const job of body.jobs || []) {
      if (job.state !== "waiting") continue;
      setWaitingJob(job.job_id, {
        agentId: id,
        message: job.message,
        ahead: job.ahead || 0,
        withdrawable: !!body.signalSupported,
        jobId: job.job_id,
      });
      (async () => {
        try {
          const evRes = await fetch("/api/agents/" + encodeURIComponent(id) + "/turns/" + encodeURIComponent(job.job_id) + "/events", { credentials: "same-origin", signal });
          if (!evRes.ok || !evRes.body) return;
          await readEvents(evRes.body, (ev) => {
            if (ev.type === "waiting") {
              updateWaitingJob(job.job_id, { ahead: ev.ahead || 0 });
            } else if (ev.type === "started") {
              updateWaitingJob(job.job_id, { started: true });
            } else if (ev.type === "done" || ev.type === "cancelled" || ev.type === "error" || ev.type === "withdrawn") {
              dropWaitingJob(job.job_id);
            }
          });
        } catch {
          // Stream closed (page/agent changed); the row stays until the next open.
        }
      })();
    }
  } catch {
    // Waiting list is best-effort: the live stream still shows progress.
  }
}

// restoreLostJobs shows messages that were waiting when wackyweb last
// stopped, once per page load, with a way to dismiss or resend them.
async function restoreLostJobs(id, gen) {
  try {
    const res = await fetch("/api/agents/" + encodeURIComponent(id) + "/turns/lost", { credentials: "same-origin" });
    if (!res.ok) return;
    const body = await res.json();
    if (currentAgent !== id || historyGen !== gen) return;
    for (const entry of body.lost || []) {
      const note = document.createElement("li");
      note.className = "turn-note lost-note";
      const label = document.createElement("span");
      label.textContent = "Lost in a restart: " + entry.message;
      note.appendChild(label);
      const resend = document.createElement("button");
      resend.type = "button";
      resend.className = "withdraw-button";
      resend.textContent = "Resend";
      resend.addEventListener("click", async () => {
        const res = await fetch("/api/agents/" + encodeURIComponent(id) + "/turns", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ message: entry.message }),
          credentials: "same-origin",
        });
        if (res.ok && await dismissLost(id, entry.job_id)) note.remove();
      });
      note.appendChild(resend);
      const dismiss = document.createElement("button");
      dismiss.type = "button";
      dismiss.className = "withdraw-button";
      dismiss.textContent = "Dismiss";
      dismiss.addEventListener("click", async () => {
        if (await dismissLost(id, entry.job_id)) note.remove();
      });
      note.appendChild(dismiss);
      $("#transcript").appendChild(note);
      scrollTranscriptToBottom();
    }
  } catch {
    // Lost list is best-effort.
  }
}

async function dismissLost(id, jobId) {
  try {
    const res = await fetch("/api/agents/" + encodeURIComponent(id) + "/turns/lost/" + encodeURIComponent(jobId), {
      method: "DELETE",
      credentials: "same-origin",
    });
    return res.ok;
  } catch {
    return false;
  }
}

async function openAgent(id) {
  if (streamAbort) streamAbort.abort();
  // End this page's streams for the previous agent's jobs; the jobs
  // themselves keep running server-side and restoreWaitingJobs
  // re-subscribes when the agent is opened again.
  for (const st of localTurns.values()) st.ac.abort();
  localTurns.clear();
  waitingJobs.clear();
  renderWaitingBlock();
  for (const c of restoreAbortControllers) c.abort();
  restoreAbortControllers = [];
  stopSessionWatch();
  clearLiveWatchTurn();
  historyGen++;
  const gen = historyGen;
  localStreamAgent = null;
  localStreamHasText = false;
  localStreamSince = "";
  activeLocalTurn = null;
  watchTurnActive = false;
  watchStreamHasText = false;
  currentAgent = id;
  lastSeq = 0;
  loadedTurns = [];
  seenSeqs = new Set();
  tailModelState = null;
  currentScratchpadEntry = null;
  highlightActiveAgent();
  if (isMobile()) setMobileSidebar(false);

  const info = agentsCache.find((a) => a.id === id);
  $("#chat-agent-name").textContent = id;
  $("#chat-agent-meta").textContent = formatAgentMeta(info);
  $("#refresh-history").hidden = false;
  $("#toggle-scratchpad").hidden = false;
  $("#empty-state").hidden = true;
  $("#chat-area").hidden = false;
  $("#transcript").replaceChildren();
  $("#send-error").hidden = true;
  updateComposer();
  updateBusyUI();
  resizeComposer();

  if (scratchpadOpen) {
    loadScratchpads();
  }
  await syncHistory(id, false);
  if (currentAgent !== id || historyGen !== gen) return;
  updateBusyUI();
  const restoreAbort = new AbortController();
  restoreAbortControllers.push(restoreAbort);
  await restoreWaitingJobs(id, gen, restoreAbort.signal);
  await restoreLostJobs(id, gen);
  startSessionWatch(id);
}

async function syncHistory(id, replaceOptimistic, fullReset = false) {
  const gen = historyGen;
  const cursor = fullReset ? 0 : lastSeq;
  const qs = cursor > 0 ? "?after_seq=" + encodeURIComponent(String(cursor)) : "";
  let res;
  try {
    res = await fetch("/api/agents/" + encodeURIComponent(id) + "/history" + qs, { credentials: "same-origin" });
  } catch (err) {
    if (currentAgent === id && historyGen === gen && !replaceOptimistic) appendNote("Could not load history: " + err.message);
    return;
  }
  if (currentAgent !== id || historyGen !== gen) return;
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    if (!replaceOptimistic) appendNote("Could not load history (" + res.status + ")");
    return;
  }
  const turns = await res.json();
  if (currentAgent !== id || historyGen !== gen) return;
  if (replaceOptimistic) {
    for (const el of $("#transcript").querySelectorAll('[data-optimistic="1"]')) {
      el.remove();
    }
  }
  if (fullReset) {
    clearLiveWatchTurn();
    loadedTurns = [];
    seenSeqs = new Set();
    lastSeq = 0;
    tailModelState = null;
    for (const turn of turns) {
      loadedTurns.push(turn);
      if (typeof turn.seq === "number" && turn.seq > 0) {
        seenSeqs.add(turn.seq);
        if (turn.seq > lastSeq) lastSeq = turn.seq;
      }
    }
    renderTranscriptItems(loadedTurns, false);
    updateAgentTurnCount(id, loadedTurns.length);
    scrollTranscriptToBottom();
    return;
  }
  if (turns.length === 0) {
    if (cursor === 0) updateAgentTurnCount(id, 0);
    return;
  }

  const added = appendDurableTurns(turns);
  if (added > 0) {
    scrollTranscriptToBottom();
  }
}

function appendDurableTurns(turns) {
  const fresh = [];
  for (const turn of turns) {
    if (!turn) continue;
    if (typeof turn.seq === "number" && turn.seq > 0) {
      if (seenSeqs.has(turn.seq)) continue;
      seenSeqs.add(turn.seq);
      if (turn.seq > lastSeq) lastSeq = turn.seq;
    }
    loadedTurns.push(turn);
    fresh.push(turn);
  }
  if (fresh.length === 0) return 0;
  const isIncremental = loadedTurns.length > fresh.length;
  renderTranscriptItems(isIncremental ? fresh : loadedTurns, isIncremental);
  updateAgentTurnCount(currentAgent, loadedTurns.length);
  return fresh.length;
}

function firstTrailingEphemeral() {
  const ul = $("#transcript");
  if (!ul) return null;
  return ul.querySelector(':scope > li[data-optimistic="1"], :scope > li[data-live-watch="1"], :scope > #typing-indicator');
}

function insertTranscriptNode(node) {
  const ul = $("#transcript");
  const anchor = firstTrailingEphemeral();
  if (anchor) {
    ul.insertBefore(node, anchor);
  } else {
    ul.appendChild(node);
  }
}

function stopSessionWatch() {
  if (watchReconnectTimer !== null) {
    clearTimeout(watchReconnectTimer);
    watchReconnectTimer = null;
  }
  if (watchAbort) {
    watchAbort.abort();
    watchAbort = null;
  }
}

function clearLiveWatchTurn() {
  if (liveWatchTurn && liveWatchTurn.li) {
    liveWatchTurn.li.remove();
  }
  liveWatchTurn = null;
  watchStreamHasText = false;
}

// Once the stored turn for a page-sent message is on screen the live bubble has
// nothing left to show: the stored turns carry the same text and tool rows, and
// anything the local stream sends from here on is stored again as a turn. Taking
// the bubble out of the transcript here keeps a turn that stops for compaction
// from being drawn twice while it is still running.
function retireLocalTurnBubble(state) {
  state.superseded = true;
  if (state.li) {
    state.li.remove();
  }
  if (state.activity) state.activity.replaceChildren();
  if (state.prose) state.prose.replaceChildren();
  state.liveTools.length = 0;
  state.streamText = "";
  localStreamHasText = false;
}

function ensureLiveWatchTurn() {
  if (liveWatchTurn && liveWatchTurn.li && liveWatchTurn.li.isConnected) {
    return liveWatchTurn;
  }
  const li = document.createElement("li");
  li.className = "turn-model";
  li.dataset.liveWatch = "1";
  const activity = document.createElement("div");
  activity.className = "turn-activity";
  const prose = document.createElement("div");
  prose.className = "prose";
  li.appendChild(activity);
  li.appendChild(prose);
  const ul = $("#transcript");
  const typing = $("#typing-indicator");
  if (typing && typing.parentNode === ul) {
    ul.insertBefore(li, typing);
  } else {
    ul.appendChild(li);
  }
  liveWatchTurn = { li, activity, prose, tools: [], streamText: "" };
  return liveWatchTurn;
}

function rerenderLiveWatchTools(lt) {
  lt.activity.replaceChildren();
  if (lt.tools.length > 0) {
    lt.activity.appendChild(makeToolRunElement(lt.tools));
  }
}

function findDurableTailTool(callId, toolName) {
  if (!tailModelState || !tailModelState.blockEl || !tailModelState.blockEl.isConnected) {
    return null;
  }
  const pending = Array.isArray(tailModelState.pendingTools) ? tailModelState.pendingTools : [];
  const flushed = Array.isArray(tailModelState.flushedRuns) ? tailModelState.flushedRuns : [];
  if (callId) {
    const byId = pending.find((t) => t.id === callId);
    if (byId) return { tool: byId, run: null };
    for (let i = flushed.length - 1; i >= 0; i--) {
      const run = flushed[i];
      const match = run.tools.find((t) => t.id === callId);
      if (match) return { tool: match, run };
    }
    return null;
  }
  if (toolName) {
    const byName = pending.find((t) => t.name === toolName && !t.hasResult);
    if (byName) return { tool: byName, run: null };
    for (let i = flushed.length - 1; i >= 0; i--) {
      const run = flushed[i];
      const match = run.tools.find((t) => t.name === toolName && !t.hasResult);
      if (match) return { tool: match, run };
    }
  }
  return null;
}

function rerenderDurableTailTools(run = null) {
  if (!tailModelState || !tailModelState.blockEl || !tailModelState.blockEl.isConnected) return;
  if (run) {
    if (!run.tools || run.tools.length === 0) return;
    const nextEl = makeToolRunElement(run.tools);
    if (run.el && run.el.parentNode === tailModelState.blockEl) {
      run.el.replaceWith(nextEl);
    } else {
      tailModelState.blockEl.appendChild(nextEl);
    }
    run.el = nextEl;
    return;
  }
  if (!tailModelState.pendingTools || tailModelState.pendingTools.length === 0) return;
  const nextEl = makeToolRunElement(tailModelState.pendingTools);
  if (tailModelState.toolRunEl && tailModelState.toolRunEl.parentNode === tailModelState.blockEl) {
    tailModelState.toolRunEl.replaceWith(nextEl);
  } else {
    tailModelState.blockEl.appendChild(nextEl);
  }
  tailModelState.toolRunEl = nextEl;
}

function scheduleWatchReconnect(agentId, gen) {
  if (watchReconnectTimer !== null) {
    clearTimeout(watchReconnectTimer);
    watchReconnectTimer = null;
  }
  if (!isLoggedIn || document.hidden || currentAgent !== agentId || historyGen !== gen) return;
  const delay = Math.min(500 * Math.pow(2, watchReconnectAttempt), 5000);
  watchReconnectAttempt++;
  watchReconnectTimer = setTimeout(() => {
    watchReconnectTimer = null;
    if (isLoggedIn && !document.hidden && currentAgent === agentId && historyGen === gen) {
      startSessionWatch(agentId);
    }
  }, delay);
}

async function startSessionWatch(agentId) {
  stopSessionWatch();
  if (!isLoggedIn || !agentId || currentAgent !== agentId || document.hidden) return;
  const gen = historyGen;
  const ac = new AbortController();
  watchAbort = ac;

  const qs =
    lastSeq > 0
      ? "since_seq=" + encodeURIComponent(String(lastSeq))
      : loadedTurns.length > 0
        ? "live_only=1"
        : "since_seq=0";
  const url = "/api/agents/" + encodeURIComponent(agentId) + "/watch?" + qs;

  try {
    const res = await fetch(url, {
      credentials: "same-origin",
      signal: ac.signal,
    });
    if (ac.signal.aborted || currentAgent !== agentId || historyGen !== gen) return;
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok || !res.body) {
      scheduleWatchReconnect(agentId, gen);
      return;
    }
    watchReconnectAttempt = 0;
    await readEvents(res.body, (ev) => {
      handleWatchEvent(agentId, gen, ev);
    });
  } catch (err) {
    if (err && err.name === "AbortError") return;
  } finally {
    if (watchAbort === ac) {
      watchAbort = null;
    }
  }
  if (!ac.signal.aborted && currentAgent === agentId && historyGen === gen && !document.hidden) {
    scheduleWatchReconnect(agentId, gen);
  }
}

async function handleWatchResync(agentId, gen) {
  if (currentAgent !== agentId || historyGen !== gen) return;
  stopSessionWatch();
  await syncHistory(agentId, false, true);
  if (currentAgent !== agentId || historyGen !== gen) return;
  startSessionWatch(agentId);
}

function handleWatchEvent(agentId, gen, ev) {
  if (!ev || currentAgent !== agentId || historyGen !== gen) return;
  const nearBottom = isNearTranscriptBottom();
  const isLocal = localStreamAgent === agentId;
  // Skip live watch events only while the local bubble is still active; once
  // the first stored model turn retires it, the watch stream draws later rounds
  // in order with stored turns.
  const skipWatchLive = isLocal && !(activeLocalTurn && activeLocalTurn.superseded);

  switch (ev.type) {
    case "resync":
      handleWatchResync(agentId, gen);
      return;
    case "turn": {
      const turn = ev.turn;
      if (!turn) return;
      const parts = Array.isArray(turn.parts) ? turn.parts : [];
      const isToolResultOnly = parts.length > 0 && parts.every((p) => p.type === "tool_result");
      const hasToolCall = parts.some((p) => p.type === "tool_call");

      if (turn.role === "user" && !isToolResultOnly) {
        // A stored user turn means this job has started: drop its
        // waiting row, and remove only its optimistic transcript
        // bubble (never the ones of messages still waiting).
        for (const [key, job] of waitingJobs) {
          if (job.agentId === agentId && String(job.message || "").trim() === String(turn.text || "").trim()) {
            dropWaitingJob(key);
            break;
          }
        }
        for (const el of $("#transcript").querySelectorAll('li.turn-user[data-optimistic="1"]')) {
          if (el.textContent.trim() === String(turn.text || "").trim()) {
            el.remove();
            break;
          }
        }
        watchTurnActive = true;
        pollBusy();
      } else if (turn.role === "model") {
        clearLiveWatchTurn();
        // Retire the oldest unretired local job for this agent (the
        // one running), not the most recently sent one.
        for (const st of localTurns.values()) {
          if (st.agentId === agentId && !st.superseded) {
            retireLocalTurnBubble(st);
            break;
          }
        }
        watchTurnActive = hasToolCall;
        if (!hasToolCall) {
          watchStreamHasText = false;
        }
      }

      const added = appendDurableTurns([turn]);
      if (added > 0 && nearBottom) {
        scrollTranscriptToBottom();
      }
      updateBusyUI();
      break;
    }
    case "token_delta":
      if (skipWatchLive || !ev.text) return;
      watchTurnActive = true;
      {
        const lt = ensureLiveWatchTurn();
        lt.streamText += ev.text;
        if (!watchStreamHasText) {
          watchStreamHasText = true;
          updateTypingIndicator();
        }
        renderProse(lt.prose, lt.streamText);
      }
      if (nearBottom) scrollTranscriptToBottom();
      break;
    case "tool_call":
      if (skipWatchLive) return;
      watchTurnActive = true;
      {
        const durable = findDurableTailTool(ev.callId, "");
        if (durable) {
          if (!durable.tool.hasResult) {
            durable.tool.status = "running";
            if (!durable.tool.args && ev.summary) durable.tool.args = ev.summary;
            rerenderDurableTailTools(durable.run);
          }
        } else {
          const lt = ensureLiveWatchTurn();
          lt.tools.push({
            id: ev.callId || "",
            name: ev.tool || "tool",
            args: ev.summary || "",
            result: "",
            status: "running",
            hasResult: false,
          });
          rerenderLiveWatchTools(lt);
        }
      }
      updateTypingIndicator();
      if (nearBottom) scrollTranscriptToBottom();
      break;
    case "tool_update":
      if (skipWatchLive) return;
      watchTurnActive = true;
      {
        const lt = liveWatchTurn && liveWatchTurn.li && liveWatchTurn.li.isConnected ? liveWatchTurn : null;
        const target = lt
          ? ev.callId
            ? lt.tools.find((t) => t.id === ev.callId)
            : lt.tools.find((t) => t.name === (ev.tool || "tool") && !t.hasResult)
          : null;
        if (target) {
          target.status = ev.status || "completed";
          target.result = ev.summary || "";
          target.hasResult = true;
          rerenderLiveWatchTools(lt);
        } else {
          const durable = findDurableTailTool(ev.callId, ev.callId ? "" : ev.tool || "tool");
          if (durable) {
            durable.tool.status = ev.status || "completed";
            if (!durable.tool.hasResult && ev.summary) {
              durable.tool.result = ev.summary;
            }
            rerenderDurableTailTools(durable.run);
          } else {
            const nextLt = ensureLiveWatchTurn();
            nextLt.tools.push({
              id: ev.callId || "",
              name: ev.tool || "tool",
              args: "",
              result: ev.summary || "",
              status: ev.status || "completed",
              hasResult: true,
            });
            rerenderLiveWatchTools(nextLt);
          }
        }
      }
      updateTypingIndicator();
      if (nearBottom) scrollTranscriptToBottom();
      break;
    case "progress":
      watchTurnActive = true;
      updateTypingIndicator();
      break;
    case "compaction":
      if (typeof ev.seq === "number" && ev.seq > lastSeq) {
        lastSeq = ev.seq;
      }
      if (ev.compaction && ev.compaction.turn) {
        appendDurableTurns([ev.compaction.turn]);
      } else {
        const count = ev.compaction && ev.compaction.compactedTurns ? ev.compaction.compactedTurns : 0;
        const msg =
          ev.compaction && ev.compaction.summary
            ? ev.compaction.summary
            : count > 0
              ? "Session compacted (" + count + " turns summarized)."
              : "Session compacted.";
        appendNote(msg);
      }
      if (nearBottom) scrollTranscriptToBottom();
      break;
    case "usage":
      if (typeof ev.seq === "number" && ev.seq > lastSeq) {
        lastSeq = ev.seq;
      }
      break;
    default:
      break;
  }
}

function scrollTranscriptToBottom() {
  const el = $("#transcript-scroll");
  el.scrollTop = el.scrollHeight;
}

function makeDisclosure(kind, title, preview, bodyText, mono) {
  const details = document.createElement("details");
  details.className = "disclosure disclosure-" + kind;

  const summary = document.createElement("summary");
  const chev = document.createElement("span");
  chev.className = "disc-chevron";
  const titleEl = document.createElement("span");
  titleEl.className = "disc-title";
  titleEl.textContent = title;
  summary.appendChild(chev);
  summary.appendChild(titleEl);
  if (preview) {
    const prevEl = document.createElement("span");
    prevEl.className = "disc-preview";
    prevEl.textContent = preview;
    summary.appendChild(prevEl);
  }
  details.appendChild(summary);

  const body = document.createElement(mono ? "pre" : "div");
  body.className = "disc-body" + (mono ? " disc-mono" : "");
  appendTextWithCasualTimes(body, bodyText || "(no details)");
  details.appendChild(body);
  return details;
}

function makeToolCallDisclosure(tool) {
  const details = document.createElement("details");
  details.className = "disclosure disclosure-tool";

  const summary = document.createElement("summary");
  const chev = document.createElement("span");
  chev.className = "disc-chevron";
  const titleEl = document.createElement("span");
  titleEl.className = "disc-title";
  titleEl.textContent = "Used " + (tool.name || "tool");
  summary.appendChild(chev);
  summary.appendChild(titleEl);
  const preview = previewLine(tool.args || tool.result);
  if (preview) {
    const prevEl = document.createElement("span");
    prevEl.className = "disc-preview";
    prevEl.textContent = preview;
    summary.appendChild(prevEl);
  }
  if (tool.status) {
    const st = document.createElement("span");
    st.className = "disc-status" + (tool.status === "error" || tool.status === "denied" ? " err" : "");
    st.textContent = tool.status;
    summary.appendChild(st);
  }
  details.appendChild(summary);

  if (tool.args) {
    const lbl = document.createElement("div");
    lbl.className = "tool-section-label";
    lbl.textContent = "Arguments";
    const pre = document.createElement("pre");
    pre.className = "tool-section-pre";
    appendTextWithCasualTimes(pre, tool.args);
    details.appendChild(lbl);
    details.appendChild(pre);
  }
  if (tool.result) {
    const lbl = document.createElement("div");
    lbl.className = "tool-section-label";
    lbl.textContent = "Result";
    const pre = document.createElement("pre");
    pre.className = "tool-section-pre";
    appendTextWithCasualTimes(pre, tool.result);
    details.appendChild(lbl);
    details.appendChild(pre);
  }
  if (!tool.args && !tool.result) {
    const pre = document.createElement("pre");
    pre.className = "disc-body disc-mono";
    pre.textContent = "(no payload)";
    details.appendChild(pre);
  }
  return details;
}

// Renders one row per tool call when length === 1, or folds contiguous runs of 2+ calls
// into a single collapsed "Used N tools" outer disclosure.
function makeToolRunElement(tools) {
  if (tools.length === 1) {
    return makeToolCallDisclosure(tools[0]);
  }
  const outer = document.createElement("details");
  outer.className = "disclosure disclosure-tool-group";

  const summary = document.createElement("summary");
  const chev = document.createElement("span");
  chev.className = "disc-chevron";
  const titleEl = document.createElement("span");
  titleEl.className = "disc-title";
  titleEl.textContent = "Used " + tools.length + " tools";
  summary.appendChild(chev);
  summary.appendChild(titleEl);

  const names = tools.map((t) => t.name || "tool");
  const prevEl = document.createElement("span");
  prevEl.className = "disc-preview";
  prevEl.textContent = previewLine(names.join(", "));
  summary.appendChild(prevEl);
  outer.appendChild(summary);

  const list = document.createElement("div");
  list.className = "tool-group-list";
  for (const t of tools) {
    list.appendChild(makeToolCallDisclosure(t));
  }
  outer.appendChild(list);
  return outer;
}

function previewLine(s) {
  if (!s) return "";
  const one = s.replace(/\s+/g, " ").trim();
  return one.length > 72 ? one.slice(0, 72) + "…" : one;
}

// Groups consecutive model/tool-result turns so each tool call pairs with its result into
// one row and multi-tool runs fold into "Used N tools" above the agent's prose.
// Preserves tailModelState across incremental watch updates so a later functionResponse
// pairs in-place with its preceding functionCall without duplicating rows.
function renderTranscriptItems(turns, appendOnly) {
  const ul = $("#transcript");
  if (!appendOnly) {
    ul.replaceChildren();
    tailModelState = null;
  }

  let modelBlock = appendOnly && tailModelState && tailModelState.blockEl.isConnected ? tailModelState.blockEl : null;
  let pendingTools = appendOnly && tailModelState && modelBlock ? tailModelState.pendingTools : [];
  let toolRunEl = appendOnly && tailModelState && modelBlock && tailModelState.toolRunEl && tailModelState.toolRunEl.isConnected ? tailModelState.toolRunEl : null;
  let flushedRuns = appendOnly && tailModelState && modelBlock && Array.isArray(tailModelState.flushedRuns) ? tailModelState.flushedRuns : [];

  const ensureModelBlock = () => {
    if (!modelBlock) {
      modelBlock = document.createElement("li");
      modelBlock.className = "turn-model";
      insertTranscriptNode(modelBlock);
    }
  };

  const renderPendingTools = () => {
    if (pendingTools.length === 0) return;
    ensureModelBlock();
    const nextEl = makeToolRunElement(pendingTools);
    if (toolRunEl && toolRunEl.parentNode === modelBlock) {
      toolRunEl.replaceWith(nextEl);
    } else {
      modelBlock.appendChild(nextEl);
    }
    toolRunEl = nextEl;
  };

  const flushTools = () => {
    if (pendingTools.length === 0) return;
    renderPendingTools();
    flushedRuns.push({ tools: pendingTools, el: toolRunEl });
    pendingTools = [];
    toolRunEl = null;
  };

  const closeModelBlock = () => {
    flushTools();
    if (modelBlock && modelBlock.childElementCount === 0) {
      modelBlock.remove();
    }
    modelBlock = null;
    toolRunEl = null;
    flushedRuns = [];
    tailModelState = null;
  };

  const rerenderFlushedRun = (run) => {
    if (!run || !run.tools || run.tools.length === 0) return;
    ensureModelBlock();
    const nextEl = makeToolRunElement(run.tools);
    if (run.el && run.el.parentNode === modelBlock) {
      run.el.replaceWith(nextEl);
    } else {
      modelBlock.appendChild(nextEl);
    }
    run.el = nextEl;
  };

  const attachToolResult = (part) => {
    // Pair with an unmatched tool call in the active model block: match exact ID
    // across pending and flushed runs when part.id is present; only fall back to
    // unmatched tool name when part.id is absent.
    if (part.id) {
      const match = pendingTools.find((t) => t.id === part.id && !t.hasResult);
      if (match) {
        match.result = part.detail || "";
        match.hasResult = true;
        return;
      }
      for (let i = flushedRuns.length - 1; i >= 0; i--) {
        const run = flushedRuns[i];
        const flushedMatch = run.tools.find((t) => t.id === part.id && !t.hasResult);
        if (flushedMatch) {
          flushedMatch.result = part.detail || "";
          flushedMatch.hasResult = true;
          rerenderFlushedRun(run);
          return;
        }
      }
    } else if (part.name) {
      const match = pendingTools.find((t) => t.name === part.name && !t.hasResult);
      if (match) {
        match.result = part.detail || "";
        match.hasResult = true;
        return;
      }
      for (let i = flushedRuns.length - 1; i >= 0; i--) {
        const run = flushedRuns[i];
        const flushedMatch = run.tools.find((t) => t.name === part.name && !t.hasResult);
        if (flushedMatch) {
          flushedMatch.result = part.detail || "";
          flushedMatch.hasResult = true;
          rerenderFlushedRun(run);
          return;
        }
      }
    }
    // Orphan result with no preceding call in this run.
    pendingTools.push({
      id: part.id || "",
      name: part.name || "tool",
      args: "",
      result: part.detail || "",
      hasResult: true,
    });
  };

  for (const turn of turns) {
    const parts = Array.isArray(turn.parts) && turn.parts.length > 0 ? turn.parts : null;
    if (turn.role === "user") {
      // Pure functionResponse turns belong to the active model tool run, not user bubbles.
      if (parts && parts.every((p) => p.type === "tool_result")) {
        for (const p of parts) attachToolResult(p);
        continue;
      }
      if (parts) {
        for (const p of parts) {
          if (p.type === "tool_result") attachToolResult(p);
        }
      }
      closeModelBlock();
      const li = document.createElement("li");
      li.className = "turn-user";
      if (parts) {
        const textBits = [];
        for (const p of parts) {
          if (p.type === "text" && p.text) textBits.push(p.text);
          else if (p.type === "attachment") {
            const chip = document.createElement("span");
            chip.className = "attach-chip";
            chip.textContent = "Image attached" + (p.mimeType ? " (" + p.mimeType + ")" : "");
            li.appendChild(chip);
          }
        }
        if (textBits.length > 0) {
          const bubble = document.createElement("div");
          bubble.className = "user-bubble";
          appendTextWithCasualTimes(bubble, textBits.join("\n"));
          li.appendChild(bubble);
        }
      } else if (turn.text) {
        const bubble = document.createElement("div");
        bubble.className = "user-bubble";
        appendTextWithCasualTimes(bubble, turn.text);
        li.appendChild(bubble);
      }
      if (li.childElementCount > 0) insertTranscriptNode(li);
      continue;
    }

    // Model turn
    ensureModelBlock();
    if (parts) {
      for (const p of parts) {
        if (p.type === "thinking") {
          flushTools();
          modelBlock.appendChild(makeDisclosure("thinking", "Thought process", previewLine(p.text), p.text, false));
        } else if (p.type === "tool_call") {
          pendingTools.push({
            id: p.id || "",
            name: p.name || "tool",
            args: p.detail || "",
            result: "",
            hasResult: false,
          });
        } else if (p.type === "tool_result") {
          attachToolResult(p);
        } else if (p.type === "attachment") {
          flushTools();
          const chip = document.createElement("span");
          chip.className = "attach-chip";
          chip.textContent = "Attachment" + (p.mimeType ? " (" + p.mimeType + ")" : "");
          modelBlock.appendChild(chip);
        } else if (p.type === "text" && p.text) {
          flushTools();
          const prose = document.createElement("div");
          prose.className = "prose";
          renderProseWithSentinels(prose, p.text, p.segments, currentAgent);
          modelBlock.appendChild(prose);
        }
      }
    } else if (turn.text) {
      flushTools();
      const prose = document.createElement("div");
      prose.className = "prose";
      renderProseWithSentinels(prose, turn.text, null, currentAgent);
      modelBlock.appendChild(prose);
    }
  }
  if (pendingTools.length > 0) {
    renderPendingTools();
  }
  if (modelBlock && modelBlock.childElementCount === 0) {
    modelBlock.remove();
    modelBlock = null;
  }
  tailModelState = modelBlock ? { blockEl: modelBlock, pendingTools, toolRunEl, flushedRuns } : null;
  updateTypingIndicator();
}

function appendUserBubble(text, optimistic) {
  const li = document.createElement("li");
  li.className = "turn-user";
  if (optimistic) li.dataset.optimistic = "1";
  const bubble = document.createElement("div");
  bubble.className = "user-bubble";
  appendTextWithCasualTimes(bubble, text);
  li.appendChild(bubble);
  $("#transcript").appendChild(li);
  scrollTranscriptToBottom();
  return li;
}

function appendStreamingModelTurn() {
  const li = document.createElement("li");
  li.className = "turn-model";
  li.dataset.optimistic = "1";
  const activity = document.createElement("div");
  activity.className = "turn-activity";
  const prose = document.createElement("div");
  prose.className = "prose";
  li.appendChild(activity);
  li.appendChild(prose);
  insertTranscriptNode(li);
  scrollTranscriptToBottom();
  return { li, activity, prose };
}

function appendNote(text, optimistic = false) {
  const li = document.createElement("li");
  li.className = "turn-note";
  if (optimistic) li.dataset.optimistic = "1";
  appendTextWithCasualTimes(li, text);
  $("#transcript").appendChild(li);
  scrollTranscriptToBottom();
}

// Inline scratchpad sentinel helpers (<SCRATCHPAD_EXPAND> & <SCRATCHPAD_DATA>, D61).
const SENTINEL_TAG_RE = /<(SCRATCHPAD_EXPAND|SCRATCHPAD_DATA)\s+([^>]+?)\s*\/?>/gi;
const SENTINEL_ATTR_RE = /(?:^|\s)(id|size|lines|mime_type|mime)=\\?["']([^"'\\\s]+)\\?["']/gi;
const SAFE_SENTINEL_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

function parseSentinelsJS(text) {
  const src = String(text || "");
  const low = src.toLowerCase();
  if (!low.includes("<scratchpad_expand") && !low.includes("<scratchpad_data")) {
    return null;
  }
  const out = [];
  let foundAny = false;
  const appendText = (s) => {
    if (!s) return;
    if (out.length > 0 && out[out.length - 1].kind === "text") {
      out[out.length - 1].text += s;
    } else {
      out.push({ kind: "text", text: s });
    }
  };
  const parseChunk = (chunk) => {
    SENTINEL_TAG_RE.lastIndex = 0;
    let cursor = 0;
    let m;
    while ((m = SENTINEL_TAG_RE.exec(chunk)) !== null) {
      const start = m.index;
      const end = SENTINEL_TAG_RE.lastIndex;
      if (start > 0 && chunk[start - 1] === "<") {
        appendText(chunk.slice(cursor, end));
        cursor = end;
        continue;
      }
      const kind = m[1].toUpperCase() === "SCRATCHPAD_EXPAND" ? "expand" : "data";
      const seg = { kind, raw: m[0] };
      SENTINEL_ATTR_RE.lastIndex = 0;
      let am;
      while ((am = SENTINEL_ATTR_RE.exec(m[2])) !== null) {
        const k = am[1].toLowerCase();
        const v = am[2].trim();
        if (k === "id" && !seg.id) seg.id = v;
        else if (k === "size") {
          const n = parseInt(v, 10);
          if (Number.isFinite(n) && n >= 0) seg.size = n;
        } else if (k === "lines") {
          const n = parseInt(v, 10);
          if (Number.isFinite(n) && n >= 0) seg.lines = n;
        } else if ((k === "mime_type" || k === "mime") && !seg.mimeType) {
          seg.mimeType = v;
        }
      }
      if (!seg.id || !SAFE_SENTINEL_ID_RE.test(seg.id) || seg.id.includes("..")) {
        appendText(chunk.slice(cursor, end));
        cursor = end;
        continue;
      }
      appendText(chunk.slice(cursor, start));
      out.push(seg);
      foundAny = true;
      cursor = end;
    }
    appendText(chunk.slice(cursor));
  };

  const lines = src.match(/[^\n]*\n|[^\n]+/g) || [];
  let buf = "";
  let inFence = false;
  for (const line of lines) {
    if (line.trimStart().startsWith("```")) {
      if (!inFence) {
        if (buf) {
          parseChunk(buf);
          buf = "";
        }
        inFence = true;
        appendText(line);
      } else {
        inFence = false;
        appendText(line);
      }
      continue;
    }
    if (inFence) appendText(line);
    else buf += line;
  }
  if (buf) parseChunk(buf);
  return foundAny ? out : null;
}

async function ensureScratchpadIndex(agentId, force = false) {
  if (!agentId) return new Map();
  const cached = scratchpadIndexCache.get(agentId);
  if (cached && !force) return cached;
  const inflightKey = agentId + (force ? ":force" : "");
  if (scratchpadIndexInFlight.has(inflightKey)) {
    return scratchpadIndexInFlight.get(inflightKey);
  }
  const p = (async () => {
    try {
      const res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/scratchpads", {
        credentials: "same-origin",
      });
      if (res.status === 401) {
        showLogin();
        return new Map();
      }
      if (!res.ok) return cached || new Map();
      const data = await res.json();
      const map = new Map();
      for (const e of data.entries || []) {
        if (e && e.id) map.set(e.id, e);
      }
      scratchpadIndexCache.set(agentId, map);
      return map;
    } catch {
      return cached || new Map();
    } finally {
      scratchpadIndexInFlight.delete(inflightKey);
    }
  })();
  scratchpadIndexInFlight.set(inflightKey, p);
  return p;
}

async function lookupScratchpadMeta(agentId, entryId) {
  let map = await ensureScratchpadIndex(agentId, false);
  if (!map.has(entryId)) {
    map = await ensureScratchpadIndex(agentId, true);
  }
  return map.get(entryId) || null;
}

async function fetchScratchpadFullText(agentId, entryId) {
  const key = agentId + ":" + entryId;
  if (scratchpadTextCache.has(key)) return scratchpadTextCache.get(key);
  try {
    const res = await fetch(
      "/api/agents/" + encodeURIComponent(agentId) + "/scratchpads/" + encodeURIComponent(entryId),
      { credentials: "same-origin" }
    );
    if (res.status === 401) {
      showLogin();
      return { status: "unavailable" };
    }
    if (res.status === 415) {
      const out = { status: "binary" };
      scratchpadTextCache.set(key, out);
      return out;
    }
    if (!res.ok) {
      return { status: "unavailable" };
    }
    const data = await res.json();
    const out = { status: "ok", text: String(data.text || "") };
    scratchpadTextCache.set(key, out);
    return out;
  } catch {
    return { status: "unavailable" };
  }
}

function looksLikeMarkdown(text) {
  const src = String(text || "").replaceAll("\r\n", "\n");
  const trimmed = src.trim();
  if (!trimmed) return false;
  // Raw JSON or unified diffs should stay code blocks.
  if (trimmed.startsWith("diff --git ") || (/^---\s/m.test(trimmed) && /^\+\+\+\s/m.test(trimmed))) {
    return false;
  }
  if ((trimmed.startsWith("{") && trimmed.endsWith("}")) || (trimmed.startsWith("[") && trimmed.endsWith("]"))) {
    try {
      JSON.parse(trimmed);
      return false;
    } catch {
      // Not valid JSON; continue heuristic.
    }
  }
  if (
    /^#{1,4}\s+\S/m.test(src) ||
    /^[-*]\s+\S/m.test(src) ||
    /^\d+\.\s+\S/m.test(src) ||
    /^>\s+\S/m.test(src) ||
    /^```/m.test(src) ||
    /\*\*[^*\n]+\*\*/.test(src)
  ) {
    return true;
  }
  return false;
}

// Strict allowlist of raster image types rendered inline via <img>; SVG is never inlined.
const INLINE_IMAGE_MIMES = new Set(["image/png", "image/jpeg", "image/gif", "image/webp"]);

function normalizedMIME(mimeType) {
  return String(mimeType || "")
    .split(";")[0]
    .trim()
    .toLowerCase();
}

function isInlineImageMIME(mimeType) {
  return INLINE_IMAGE_MIMES.has(normalizedMIME(mimeType));
}

function isSVGMIME(mimeType) {
  const mt = normalizedMIME(mimeType);
  return mt === "image/svg+xml" || mt === "image/svg";
}

function scratchpadRawURL(agentId, entryId, download = false) {
  return (
    "/api/agents/" +
    encodeURIComponent(agentId) +
    "/scratchpads/" +
    encodeURIComponent(entryId) +
    "/raw" +
    (download ? "?download=1" : "")
  );
}

function makeFileIconSVG() {
  const tpl = $("#file-icon-tpl");
  return tpl.content.firstElementChild.cloneNode(true);
}

function makeDownloadIconSVG() {
  const tpl = $("#download-icon-tpl");
  return tpl.content.firstElementChild.cloneNode(true);
}

function makeScratchpadImageCard(agentId, entryId, meta) {
  const box = document.createElement("div");
  box.className = "sp-expand sp-image-card";
  box.dataset.scratchpadId = entryId;

  const rawURL = scratchpadRawURL(agentId, entryId, false);
  const downloadURL = scratchpadRawURL(agentId, entryId, true);

  const bar = document.createElement("div");
  bar.className = "sp-expand-bar";
  const barLeft = document.createElement("span");
  barLeft.className = "sp-expand-bar-left";
  const idSpan = document.createElement("span");
  idSpan.className = "sp-expand-id";
  idSpan.textContent = entryId;
  const metaSpan = document.createElement("span");
  const metaBits = [];
  if (meta && meta.mimeType) metaBits.push(normalizedMIME(meta.mimeType));
  if (meta && typeof meta.size === "number" && meta.size > 0) metaBits.push(formatBytes(meta.size));
  metaSpan.textContent = metaBits.join(" · ");
  barLeft.appendChild(idSpan);
  barLeft.appendChild(metaSpan);

  const actions = document.createElement("span");
  actions.className = "sp-card-actions";
  const dlLink = document.createElement("a");
  dlLink.className = "sp-expand-open";
  dlLink.href = downloadURL;
  dlLink.setAttribute("download", "");
  dlLink.textContent = "Download";
  const openBtn = document.createElement("button");
  openBtn.type = "button";
  openBtn.className = "sp-expand-open";
  openBtn.textContent = "Open";
  openBtn.addEventListener("click", () => openScratchpadEntryById(agentId, entryId));
  actions.appendChild(dlLink);
  actions.appendChild(openBtn);

  bar.appendChild(barLeft);
  bar.appendChild(actions);
  box.appendChild(bar);

  const body = document.createElement("div");
  body.className = "sp-image-body";
  const link = document.createElement("a");
  link.className = "sp-image-link";
  link.href = rawURL;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.title = "Open full size";

  const img = document.createElement("img");
  img.className = "sp-image-img";
  img.src = rawURL;
  img.alt = "Scratchpad " + entryId;
  img.loading = "lazy";
  img.addEventListener("error", () => {
    body.replaceChildren();
    const fallback = document.createElement("div");
    fallback.className = "sp-image-fallback";
    fallback.textContent = "Image preview unavailable (" + entryId + ")";
    body.appendChild(fallback);
  });

  link.appendChild(img);
  body.appendChild(link);
  box.appendChild(body);
  return box;
}

function makeScratchpadFileCard(agentId, entryId, meta) {
  const card = document.createElement("div");
  card.className = "sp-file-card";
  card.dataset.scratchpadId = entryId;

  const left = document.createElement("span");
  left.className = "sp-data-left";
  left.appendChild(makeFileIconSVG());

  const info = document.createElement("span");
  info.className = "sp-data-info";
  const idEl = document.createElement("span");
  idEl.className = "sp-data-id";
  idEl.textContent = entryId;

  const bits = [];
  const mimeType = meta && meta.mimeType ? normalizedMIME(meta.mimeType) : "application/octet-stream";
  bits.push(mimeType);
  if (meta && typeof meta.size === "number" && meta.size > 0) {
    bits.push(formatBytes(meta.size));
  }
  const metaEl = document.createElement("span");
  metaEl.className = "sp-data-meta";
  metaEl.textContent = bits.join(" · ");

  info.appendChild(idEl);
  info.appendChild(metaEl);
  left.appendChild(info);

  const actions = document.createElement("span");
  actions.className = "sp-file-actions";

  const openBtn = document.createElement("button");
  openBtn.type = "button";
  openBtn.className = "sp-expand-open";
  openBtn.textContent = "Open";
  openBtn.addEventListener("click", () => openScratchpadEntryById(agentId, entryId));

  const dl = document.createElement("a");
  dl.className = "sp-file-download";
  dl.href = scratchpadRawURL(agentId, entryId, true);
  dl.setAttribute("download", "");
  dl.appendChild(makeDownloadIconSVG());
  const dlTxt = document.createElement("span");
  dlTxt.textContent = "Download";
  dl.appendChild(dlTxt);

  actions.appendChild(openBtn);
  actions.appendChild(dl);

  card.appendChild(left);
  card.appendChild(actions);
  return card;
}

async function openScratchpadEntryById(agentId, entryId) {
  if (!agentId || !entryId) return;
  setScratchpadPanel(true);
  await loadScratchpads();
  if (currentAgent !== agentId) return;
  const meta = await lookupScratchpadMeta(agentId, entryId);
  if (currentAgent !== agentId) return;
  if (meta) {
    await openScratchpadEntry(meta);
  } else {
    $("#scratchpad-error").textContent = "Scratchpad entry " + entryId + " is unavailable.";
    $("#scratchpad-error").hidden = false;
  }
}

function makeUnavailableChip(entryId) {
  const span = document.createElement("span");
  span.className = "sp-unavailable";
  span.textContent = "scratchpad " + entryId + " (unavailable)";
  span.title = "Scratchpad entry " + entryId + " is missing or evicted";
  return span;
}

function makeScratchpadDataCard(agentId, seg, meta) {
  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "sp-data-card";
  btn.dataset.scratchpadId = seg.id;

  const left = document.createElement("span");
  left.className = "sp-data-left";
  left.appendChild(makeFileIconSVG());

  const info = document.createElement("span");
  info.className = "sp-data-info";
  const idEl = document.createElement("span");
  idEl.className = "sp-data-id";
  idEl.textContent = seg.id;

  const bits = [];
  const size = meta && typeof meta.size === "number" ? meta.size : seg.size;
  const lines = meta && typeof meta.lines === "number" ? meta.lines : seg.lines;
  const mimeType = (meta && meta.mimeType) || seg.mimeType || "";
  const isBinary = !!(meta && meta.isBinary);
  if (typeof size === "number" && size > 0) bits.push(formatBytes(size));
  if (isBinary || mimeType) {
    bits.push(mimeType || "binary");
  } else if (typeof lines === "number" && lines > 0) {
    bits.push(lines + " line" + (lines === 1 ? "" : "s"));
  }
  const metaEl = document.createElement("span");
  metaEl.className = "sp-data-meta";
  metaEl.textContent = bits.length > 0 ? bits.join(" · ") : "Scratchpad entry";

  info.appendChild(idEl);
  info.appendChild(metaEl);
  left.appendChild(info);

  const action = document.createElement("span");
  action.className = "sp-data-action";
  action.textContent = "Open →";

  btn.appendChild(left);
  btn.appendChild(action);
  btn.addEventListener("click", () => openScratchpadEntryById(agentId, seg.id));
  return btn;
}

function renderExpandedTextBox(slot, agentId, entryId, text, meta) {
  const box = document.createElement("div");
  box.className = "sp-expand";
  box.dataset.scratchpadId = entryId;

  const normalized = String(text || "").replaceAll("\r\n", "\n").replace(/\n$/, "");
  const allLines = normalized === "" ? [] : normalized.split("\n");
  const totalLines = allLines.length;
  const isMd = looksLikeMarkdown(normalized);

  const bar = document.createElement("div");
  bar.className = "sp-expand-bar";
  const barLeft = document.createElement("span");
  barLeft.className = "sp-expand-bar-left";
  const idSpan = document.createElement("span");
  idSpan.className = "sp-expand-id";
  idSpan.textContent = entryId;
  const metaSpan = document.createElement("span");
  const metaBits = [totalLines + " line" + (totalLines === 1 ? "" : "s")];
  if (meta && typeof meta.size === "number" && meta.size > 0) {
    metaBits.push(formatBytes(meta.size));
  }
  metaSpan.textContent = metaBits.join(" · ");
  barLeft.appendChild(idSpan);
  barLeft.appendChild(metaSpan);

  const openBtn = document.createElement("button");
  openBtn.type = "button";
  openBtn.className = "sp-expand-open";
  openBtn.textContent = "Open";
  openBtn.addEventListener("click", () => openScratchpadEntryById(agentId, entryId));
  bar.appendChild(barLeft);
  bar.appendChild(openBtn);
  box.appendChild(bar);

  const body = document.createElement("div");
  body.className = "sp-expand-body" + (isMd ? "" : " is-code");
  box.appendChild(body);

  let expanded = totalLines <= EXPAND_COLLAPSE_LINES;
  box.classList.toggle("is-collapsed", !expanded);
  const paintBody = () => {
    body.replaceChildren();
    const visibleText = expanded ? normalized : allLines.slice(0, EXPAND_COLLAPSE_LINES).join("\n");
    if (isMd) {
      const mdWrap = document.createElement("div");
      mdWrap.className = "prose";
      renderProse(mdWrap, visibleText);
      body.appendChild(mdWrap);
    } else {
      const pre = document.createElement("pre");
      pre.className = "code-block";
      const code = document.createElement("code");
      appendTextWithCasualTimes(code, visibleText);
      pre.appendChild(code);
      body.appendChild(pre);
    }
  };
  paintBody();

  if (totalLines > EXPAND_COLLAPSE_LINES) {
    const footer = document.createElement("div");
    footer.className = "sp-expand-footer";
    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "sp-expand-more";
    toggle.textContent = "Show all " + totalLines + " lines";
    toggle.addEventListener("click", () => {
      expanded = !expanded;
      box.classList.toggle("is-collapsed", !expanded);
      paintBody();
      toggle.textContent = expanded ? "Show fewer lines" : "Show all " + totalLines + " lines";
    });
    footer.appendChild(toggle);
    box.appendChild(footer);
  }

  slot.replaceWith(box);
}

function renderExpandSentinel(container, agentId, seg) {
  const slot = document.createElement("div");
  slot.className = "sp-unavailable";
  slot.textContent = "Loading scratchpad " + seg.id + "…";
  container.appendChild(slot);

  (async () => {
    const meta = await lookupScratchpadMeta(agentId, seg.id);
    if (!slot.isConnected || currentAgent !== agentId) return;
    if (!meta) {
      const nearBottom = isNearTranscriptBottom();
      slot.replaceWith(makeUnavailableChip(seg.id));
      if (nearBottom) scrollTranscriptToBottom();
      return;
    }
    if (meta.isBinary || isInlineImageMIME(meta.mimeType) || isSVGMIME(meta.mimeType)) {
      const nearBottom = isNearTranscriptBottom();
      if (isInlineImageMIME(meta.mimeType)) {
        slot.replaceWith(makeScratchpadImageCard(agentId, seg.id, meta));
      } else {
        slot.replaceWith(makeScratchpadFileCard(agentId, seg.id, meta));
      }
      if (nearBottom) scrollTranscriptToBottom();
      return;
    }
    const fetched = await fetchScratchpadFullText(agentId, seg.id);
    if (!slot.isConnected || currentAgent !== agentId) return;
    const nearBottom = isNearTranscriptBottom();
    if (fetched.status === "binary") {
      if (isInlineImageMIME(meta.mimeType)) {
        slot.replaceWith(makeScratchpadImageCard(agentId, seg.id, meta));
      } else {
        slot.replaceWith(makeScratchpadFileCard(agentId, seg.id, meta));
      }
      if (nearBottom) scrollTranscriptToBottom();
      return;
    }
    if (fetched.status !== "ok") {
      slot.replaceWith(makeUnavailableChip(seg.id));
      if (nearBottom) scrollTranscriptToBottom();
      return;
    }
    renderExpandedTextBox(slot, agentId, seg.id, fetched.text, meta);
    if (nearBottom) scrollTranscriptToBottom();
  })();
}

function renderDataSentinel(container, agentId, seg) {
  const card = makeScratchpadDataCard(agentId, seg, null);
  container.appendChild(card);

  // Enrich metadata from ListScratchpads if the tag omitted size/lines/mime.
  (async () => {
    const meta = await lookupScratchpadMeta(agentId, seg.id);
    if (!card.isConnected || currentAgent !== agentId) return;
    if (meta) {
      card.replaceWith(makeScratchpadDataCard(agentId, seg, meta));
    }
  })();
}

function renderProseWithSentinels(container, src, preParsedSegments, agentId) {
  container.replaceChildren();
  const segs = Array.isArray(preParsedSegments) && preParsedSegments.length > 0 ? preParsedSegments : parseSentinelsJS(src);
  if (!segs || !agentId) {
    renderProse(container, src);
    return;
  }
  for (const seg of segs) {
    if (seg.kind === "text") {
      if (seg.text && seg.text.trim() !== "") {
        const sub = document.createElement("div");
        renderProse(sub, seg.text);
        while (sub.firstChild) container.appendChild(sub.firstChild);
      }
    } else if (seg.kind === "expand") {
      renderExpandSentinel(container, agentId, seg);
    } else if (seg.kind === "data") {
      renderDataSentinel(container, agentId, seg);
    }
  }
}

// Safe DOM-only Markdown prose renderer (no innerHTML, offline, CSP-safe).
function renderProse(container, src) {
  container.replaceChildren();
  const lines = String(src || "").replaceAll("\r\n", "\n").split("\n");
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim() === "") {
      i++;
      continue;
    }
    // Fenced code block
    if (line.trimStart().startsWith("```")) {
      const codeLines = [];
      i++;
      while (i < lines.length && !lines[i].trimStart().startsWith("```")) {
        codeLines.push(lines[i]);
        i++;
      }
      if (i < lines.length) i++;
      const pre = document.createElement("pre");
      pre.className = "code-block";
      const code = document.createElement("code");
      appendTextWithCasualTimes(code, codeLines.join("\n"));
      pre.appendChild(code);
      container.appendChild(pre);
      continue;
    }
    // Headings
    const hm = line.match(/^(#{1,4})\s+(.+)$/);
    if (hm) {
      const h = document.createElement(hm[1].length <= 2 ? "h3" : "h4");
      renderInline(h, hm[2]);
      container.appendChild(h);
      i++;
      continue;
    }
    // Blockquote
    if (line.startsWith("> ")) {
      const bq = document.createElement("blockquote");
      const qLines = [];
      while (i < lines.length && lines[i].startsWith("> ")) {
        qLines.push(lines[i].slice(2));
        i++;
      }
      const p = document.createElement("p");
      renderInline(p, qLines.join("\n"));
      bq.appendChild(p);
      container.appendChild(bq);
      continue;
    }
    // Unordered list
    if (/^[-*]\s+/.test(line)) {
      const ul = document.createElement("ul");
      while (i < lines.length && /^[-*]\s+/.test(lines[i])) {
        const li = document.createElement("li");
        renderInline(li, lines[i].replace(/^[-*]\s+/, ""));
        ul.appendChild(li);
        i++;
      }
      container.appendChild(ul);
      continue;
    }
    // Ordered list
    if (/^\d+\.\s+/.test(line)) {
      const ol = document.createElement("ol");
      while (i < lines.length && /^\d+\.\s+/.test(lines[i])) {
        const li = document.createElement("li");
        renderInline(li, lines[i].replace(/^\d+\.\s+/, ""));
        ol.appendChild(li);
        i++;
      }
      container.appendChild(ol);
      continue;
    }
    // Paragraph
    const pLines = [];
    while (
      i < lines.length &&
      lines[i].trim() !== "" &&
      !lines[i].trimStart().startsWith("```") &&
      !/^#{1,4}\s+/.test(lines[i]) &&
      !lines[i].startsWith("> ") &&
      !/^[-*]\s+/.test(lines[i]) &&
      !/^\d+\.\s+/.test(lines[i])
    ) {
      pLines.push(lines[i]);
      i++;
    }
    const p = document.createElement("p");
    renderInline(p, pLines.join("\n"));
    container.appendChild(p);
  }
}

function renderInline(parent, text) {
  const re = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*\n]+\*)/g;
  let last = 0;
  let m;
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) {
      appendTextWithCasualTimes(parent, text.slice(last, m.index));
    }
    const tok = m[0];
    if (tok.startsWith("`")) {
      const el = document.createElement("code");
      appendTextWithCasualTimes(el, tok.slice(1, -1));
      parent.appendChild(el);
    } else if (tok.startsWith("**")) {
      const el = document.createElement("strong");
      appendTextWithCasualTimes(el, tok.slice(2, -2));
      parent.appendChild(el);
    } else {
      const el = document.createElement("em");
      appendTextWithCasualTimes(el, tok.slice(1, -1));
      parent.appendChild(el);
    }
    last = re.lastIndex;
  }
  if (last < text.length) {
    appendTextWithCasualTimes(parent, text.slice(last));
  }
}

function resizeComposer() {
  const ta = $("#message");
  ta.style.height = "auto";
  ta.style.height = Math.min(ta.scrollHeight, 180) + "px";
}

// renderWaitingBlock redraws the waiting block from waitingJobs. The
// block lives below the transcript, so a stored turn can never remove
// a waiting message; a message moves into the transcript only when
// its turn starts.
function renderWaitingBlock() {
  const block = $("#waiting-block");
  if (!block) return;
  block.replaceChildren();
  let any = false;
  for (const [key, job] of waitingJobs) {
    if (job.agentId !== currentAgent) continue;
    any = true;
    const li = document.createElement("li");
    li.className = "turn-user waiting-row";
    li.dataset.jobKey = key;
    const bubble = document.createElement("div");
    bubble.className = "user-bubble";
    appendTextWithCasualTimes(bubble, job.message);
    li.appendChild(bubble);
    const note = document.createElement("li");
    note.className = "turn-note queued-note";
    const label = document.createElement("span");
    label.textContent = !job.jobId ? "Sending…" : job.started ? "Running…" : job.ahead > 0 ? "Queued — " + job.ahead + " ahead" : "Queued — agent busy";
    note.appendChild(label);
    if (job.withdrawable && job.jobId && !job.started) {
      const withdraw = document.createElement("button");
      withdraw.type = "button";
      withdraw.className = "withdraw-button";
      withdraw.textContent = "Withdraw";
      withdraw.addEventListener("click", async () => {
        const del = await fetch("/api/agents/" + encodeURIComponent(job.agentId) + "/turns/" + encodeURIComponent(job.jobId), {
          method: "DELETE",
          credentials: "same-origin",
        });
        if (del.ok) waitingJobs.delete(job.jobId), renderWaitingBlock();
      });
      note.appendChild(withdraw);
    }
    li.appendChild(note);
    block.appendChild(li);
  }
  block.hidden = !any;
}

// Only sending and restoreWaitingJobs may create a row; updates
// (started, waiting, ahead) never resurrect a dropped one.
function setWaitingJob(key, patch) {
  const job = waitingJobs.get(key) || { agentId: currentAgent, message: "", ahead: 0, withdrawable: false, jobId: null };
  Object.assign(job, patch);
  waitingJobs.set(key, job);
  renderWaitingBlock();
}

function updateWaitingJob(key, patch) {
  const job = waitingJobs.get(key);
  if (!job) return;
  Object.assign(job, patch);
  renderWaitingBlock();
}

function dropWaitingJob(key) {
  if (waitingJobs.delete(key)) renderWaitingBlock();
}

// The composer is always usable: sending while a turn runs enqueues
// the message in the server's line. Stop stays reachable beside Send
// and stops only the running turn.
function updateComposer() {
  $("#send-button").hidden = false;
  $("#send-button").disabled = false;
  $("#message").disabled = false;
  const anyLocal = [...localTurns.values()].some((st) => st.agentId === currentAgent);
  $("#cancel-button").hidden = !anyLocal && !isAgentBusy(currentAgent);
  $("#cancel-button").disabled = false;
}

$("#message").addEventListener("input", resizeComposer);

$("#message").addEventListener("keydown", (e) => {
  if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
    e.preventDefault();
    $("#send-form").requestSubmit();
    return;
  }
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing && window.matchMedia("(pointer: fine)").matches) {
    e.preventDefault();
    $("#send-form").requestSubmit();
  }
});

$("#send-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const message = $("#message").value.trim();
  const agentId = currentAgent;
  if (!message || !agentId) return;
  $("#message").value = "";
  resizeComposer();
  $("#send-error").hidden = true;
  // POSTs go out one at a time, in click order, so quick successive
  // sends enter the server's line in the order they were sent.
  sendChain = sendChain.then(() => doSend(message, agentId));
  sendChain.catch(() => {});
});

async function doSend(message, agentId) {
  const pendingKey = "pending:" + Date.now() + ":" + Math.random().toString(36).slice(2, 8);
  setWaitingJob(pendingKey, { agentId, message, ahead: 0, withdrawable: false, jobId: null });
  const localState = {
    agentId,
    pendingKey,
    jobId: null,
    li: null,
    userLi: null,
    activity: null,
    prose: null,
    liveTools: [],
    streamText: "",
    superseded: false,
    started: false,
    moved: false,
    ac: new AbortController(),
  };
  activeLocalTurn = localState;
  localStreamAgent = agentId;
  localStreamHasText = false;
  localStreamSince = new Date().toISOString();
  updateComposer();
  updateBusyUI();
  const ac = localState.ac;
  streamAbort = ac;
  try {
    const turnReq = { message };
    if (activePushEndpoint) {
      turnReq.pushEndpoint = activePushEndpoint;
    }
    const res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/turns", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(turnReq),
      credentials: "same-origin",
      signal: ac.signal,
    });
    const failSend = (noteText) => {
      dropWaitingJob(pendingKey);
      if (streamAbort === ac) {
        streamAbort = null;
        localStreamAgent = null;
        localStreamHasText = false;
        localStreamSince = "";
        activeLocalTurn = null;
      }
      if (noteText) appendNote(noteText, true);
      // Put the text back so a failed send is not lost.
      if (!$("#message").value.trim()) {
        $("#message").value = message;
        resizeComposer();
      }
      updateComposer();
      updateBusyUI();
    };
    if (res.status === 401) {
      failSend(null);
      showLogin();
      return;
    }
    if (!res.ok) {
      failSend("Request failed (" + res.status + ")");
      return;
    }
    const ack = await res.json();
    if (!ack || !ack.job_id) {
      failSend("Request failed: no job id");
      return;
    }
    localState.jobId = ack.job_id;
    localTurns.set(ack.job_id, localState);
    // Bind the waiting row to the real job so Withdraw works.
    const job = waitingJobs.get(pendingKey) || { agentId, message, ahead: 0 };
    waitingJobs.delete(pendingKey);
    job.jobId = ack.job_id;
    job.withdrawable = true;
    waitingJobs.set(ack.job_id, job);
    renderWaitingBlock();
    consumeEvents(localState, ack.job_id, agentId, message);
  } catch (err) {
    dropWaitingJob(pendingKey);
    if (streamAbort === ac) {
      streamAbort = null;
      localStreamAgent = null;
      localStreamHasText = false;
      localStreamSince = "";
      activeLocalTurn = null;
    }
    if (err.name !== "AbortError" && !$("#message").value.trim()) {
      $("#message").value = message;
      resizeComposer();
    }
    if (err.name === "AbortError") {
      if (currentAgent === agentId) appendNote("Cancelled.");
    } else {
      $("#send-error").textContent = "Request failed: " + err.message;
      $("#send-error").hidden = false;
    }
    updateComposer();
    updateBusyUI();
  }
}

// consumeEvents follows one job's event stream until it ends, then
// refreshes history. It runs independently of other jobs. The message
// sits in the waiting block until the turn starts, then moves into
// the transcript (user bubble, then model bubble) in start order.
async function consumeEvents(localState, jobId, agentId, message) {
  const ac = localState.ac;
  let sawTerminal = false;
  let sawDone = false;
  const ensureModelBubble = () => {
    if (localState.moved) return;
    localState.moved = true;
    localState.started = true;
    startedOrder.push(jobId);
    // Only the model bubble is drawn by the page. The user message
    // stays in the waiting block until its stored turn arrives over
    // the watch stream, which inserts before this bubble.
    const modelTurn = appendStreamingModelTurn();
    localState.li = modelTurn.li;
    localState.activity = modelTurn.activity;
    localState.prose = modelTurn.prose;
  };
  const rerenderLiveTools = () => {
    localState.activity.replaceChildren();
    if (localState.liveTools.length > 0) {
      localState.activity.appendChild(makeToolRunElement(localState.liveTools));
    }
  };
  try {
    const evRes = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/turns/" + encodeURIComponent(jobId) + "/events", {
      credentials: "same-origin",
      signal: ac.signal,
    });
    if (!evRes.ok || !evRes.body) {
      appendNote("Request failed (" + evRes.status + ")", true);
      sawTerminal = true;
      return;
    }
    await readEvents(evRes.body, (ev) => {
      switch (ev.type) {
        case "waiting":
          updateWaitingJob(jobId, { ahead: ev.ahead || 0 });
          break;
        case "started":
          localState.started = true;
          updateWaitingJob(jobId, { started: true });
          break;
        case "text":
          ensureModelBubble();
          localState.streamText += ev.text;
          if (!localState.superseded) {
            if (ev.text && !localStreamHasText) {
              localStreamHasText = true;
              updateTypingIndicator();
            }
            renderProse(localState.prose, localState.streamText);
          }
          break;
        case "tool_call":
          ensureModelBubble();
          localState.liveTools.push({
            id: ev.callId || "",
            name: ev.tool || "tool",
            args: ev.summary || "",
            result: "",
            status: "running",
            hasResult: false,
          });
          if (!localState.superseded) rerenderLiveTools();
          break;
        case "tool_update": {
          ensureModelBubble();
          const target = ev.callId
            ? localState.liveTools.find((t) => t.id === ev.callId)
            : localState.liveTools.find((t) => t.name === (ev.tool || "tool") && !t.hasResult);
          if (target) {
            target.status = ev.status || "completed";
            target.result = ev.summary || "";
            target.hasResult = true;
          } else {
            localState.liveTools.push({
              id: ev.callId || "",
              name: ev.tool || "tool",
              args: "",
              result: ev.summary || "",
              status: ev.status || "completed",
              hasResult: true,
            });
          }
          if (!localState.superseded) rerenderLiveTools();
          break;
        }
        case "warning":
          appendNote("warning: " + ev.text, true);
          break;
        case "cancelled": {
          sawTerminal = true;
          const note = document.createElement("li");
          note.className = "turn-note";
          note.textContent = "Turn cancelled.";
          if (localState.li && localState.li.parentNode === $("#transcript")) {
            localState.li.insertAdjacentElement("afterend", note);
          } else {
            $("#transcript").appendChild(note);
          }
          break;
        }
        case "withdrawn":
          sawTerminal = true;
          dropWaitingJob(jobId);
          appendNote("Queued message withdrawn.");
          break;
        case "done":
          sawTerminal = true;
          sawDone = true;
          break;
        case "error":
          sawTerminal = true;
          appendNote("Error: " + ev.error);
          break;
        default:
          break;
      }
      scrollTranscriptToBottom();
    });
    if (!sawTerminal && !ac.signal.aborted) {
      appendNote("Stream ended unexpectedly.");
    }
  } catch (err) {
    if (err.name === "AbortError") {
      if (currentAgent === agentId && !sawTerminal) {
        appendNote("Cancelled.");
      }
    } else {
      $("#send-error").textContent = "Stream failed: " + err.message;
      $("#send-error").hidden = false;
    }
  } finally {
    localTurns.delete(jobId);
    dropWaitingJob(jobId);
    startedOrder = startedOrder.filter((id) => id !== jobId);
    if (streamAbort === ac) {
      streamAbort = null;
      localStreamAgent = null;
      localStreamHasText = false;
      localStreamSince = "";
      activeLocalTurn = null;
      if (currentAgent === agentId) {
        watchTurnActive = false;
        clearLiveWatchTurn();
      }
    }
    updateComposer();
    updateBusyUI();
    if (sawDone && currentAgent === agentId) {
      await syncHistory(agentId, true);
    }
    pollBusy();
  }
}

$("#cancel-button").addEventListener("click", async () => {
  const agentId = currentAgent;
  if (!agentId) return;
  $("#cancel-button").disabled = true;
  // Stop only the running turn: CancelTurn is agent-keyed and waiting
  // jobs stay in the line. Fall back to ending only the started job's
  // own stream if the server call fails.
  const running = [...localTurns.values()].find((st) => st.agentId === agentId && st.started);
  try {
    const res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/cancel", {
      method: "POST",
      credentials: "same-origin",
    });
    if (!res.ok && running) running.ac.abort();
  } catch {
    if (running) running.ac.abort();
  } finally {
    updateComposer();
  }
});

$("#attach-button").addEventListener("click", () => {
  if (!currentAgent) return;
  $("#send-error").hidden = true;
  $("#media-file").click();
});

$("#media-file").addEventListener("change", async () => {
  const input = $("#media-file");
  const file = input.files && input.files[0];
  input.value = "";
  const agentId = currentAgent;
  if (!file || !agentId) return;

  $("#send-error").hidden = true;
  if (file.size > MAX_MEDIA_BYTES) {
    const mb = (file.size / (1024 * 1024)).toFixed(1);
    $("#send-error").textContent = "Image is too large (" + mb + " MB). Maximum size is 10 MB.";
    $("#send-error").hidden = false;
    return;
  }

  const status = $("#upload-status");
  $("#attach-button").disabled = true;
  status.textContent = "Uploading…";
  status.hidden = false;
  try {
    const form = new FormData();
    form.append("file", file, file.name);
    const res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/media", {
      method: "POST",
      body: form,
      credentials: "same-origin",
    });
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok) {
      const msg = (await res.text()).trim() || ("Upload failed (" + res.status + ")");
      $("#send-error").textContent = msg;
      $("#send-error").hidden = false;
      return;
    }
    const data = await res.json();
    if (currentAgent === agentId) {
      const attTurn = {
        seq: data.seq,
        role: data.role || "user",
        text: data.text,
        parts: [{ type: "attachment", mimeType: data.mimeType }],
      };
      if (appendDurableTurns([attTurn]) > 0) {
        scrollTranscriptToBottom();
      }
    }
  } catch (err) {
    $("#send-error").textContent = "Upload failed: " + err.message;
    $("#send-error").hidden = false;
  } finally {
    status.hidden = true;
    status.textContent = "";
    $("#attach-button").disabled = streamAbort !== null;
  }
});

// Right-panel scratchpad browser (read-only)
async function loadScratchpads() {
  const agentId = currentAgent;
  if (!agentId) return;
  $("#scratchpad-meta").textContent = "…";
  $("#scratchpad-error").hidden = true;
  $("#scratchpad-list").replaceChildren();
  showScratchpadListView();

  let res;
  try {
    res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/scratchpads", { credentials: "same-origin" });
  } catch (err) {
    if (currentAgent !== agentId) return;
    $("#scratchpad-meta").textContent = "";
    $("#scratchpad-error").textContent = "Could not list scratchpads: " + err.message;
    $("#scratchpad-error").hidden = false;
    return;
  }
  if (currentAgent !== agentId) return;
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    $("#scratchpad-meta").textContent = "";
    $("#scratchpad-error").textContent = "Could not list scratchpads (" + res.status + ")";
    $("#scratchpad-error").hidden = false;
    return;
  }
  const data = await res.json();
  if (currentAgent !== agentId) return;
  const entries = data.entries || [];
  $("#scratchpad-meta").textContent = data.maxCapacity ? entries.length + "/" + data.maxCapacity : String(entries.length);

  const list = $("#scratchpad-list");
  list.replaceChildren();
  if (entries.length === 0) {
    const li = document.createElement("li");
    li.className = "sp-empty";
    li.textContent = "No scratchpad entries for this agent.";
    list.appendChild(li);
    return;
  }
  for (const e of entries) {
    const li = document.createElement("li");
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "sp-row";

    const top = document.createElement("div");
    top.className = "sp-row-top";
    const idSpan = document.createElement("span");
    idSpan.className = "sp-id";
    idSpan.textContent = e.id;
    const sizeSpan = document.createElement("span");
    sizeSpan.className = "sp-meta";
    sizeSpan.textContent = e.isBinary
      ? isInlineImageMIME(e.mimeType)
        ? "image"
        : "file"
      : e.lines + " lines";
    top.appendChild(idSpan);
    top.appendChild(sizeSpan);

    const sub = document.createElement("div");
    sub.className = "sp-meta";
    const bits = [formatBytes(e.size)];
    if (e.isBinary && e.mimeType) bits.push(e.mimeType);
    if (e.createdBy) bits.push(e.createdBy);
    sub.textContent = bits.join(" · ");

    btn.appendChild(top);
    btn.appendChild(sub);
    btn.addEventListener("click", () => openScratchpadEntry(e));
    li.appendChild(btn);
    list.appendChild(li);
  }
}

function showScratchpadListView() {
  currentScratchpadEntry = null;
  scratchpadOffset = 0;
  $("#scratchpad-viewer").hidden = true;
  $("#scratchpad-list-view").hidden = false;
  $("#scratchpad-binary-view").hidden = true;
  $("#scratchpad-binary-view").replaceChildren();
  $("#scratchpad-content").hidden = false;
  $("#scratchpad-content").textContent = "";
  $("#scratchpad-matches").replaceChildren();
  $("#scratchpad-search-meta").hidden = true;
  $("#scratchpad-query").value = "";
  $("#scratchpad-more").hidden = true;
}

function renderScratchpadPanelBinary(agentId, entry) {
  const container = $("#scratchpad-binary-view");
  container.replaceChildren();
  container.hidden = false;

  const rawURL = scratchpadRawURL(agentId, entry.id, false);
  const downloadURL = scratchpadRawURL(agentId, entry.id, true);
  const mimeLabel = entry.mimeType ? normalizedMIME(entry.mimeType) : "application/octet-stream";

  if (isInlineImageMIME(entry.mimeType)) {
    const link = document.createElement("a");
    link.className = "sp-panel-img-link";
    link.href = rawURL;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.title = "Open full size";

    const img = document.createElement("img");
    img.className = "sp-panel-img";
    img.src = rawURL;
    img.alt = "Scratchpad " + entry.id;
    img.addEventListener("error", () => {
      link.replaceWith(
        (() => {
          const fallback = document.createElement("div");
          fallback.className = "sp-image-fallback";
          fallback.textContent = "Image preview unavailable (" + entry.id + ")";
          return fallback;
        })()
      );
    });
    link.appendChild(img);
    container.appendChild(link);
  } else {
    const header = document.createElement("div");
    header.className = "sp-panel-file-head";
    header.appendChild(makeFileIconSVG());
    const idEl = document.createElement("span");
    idEl.className = "sp-data-id";
    idEl.textContent = entry.id;
    header.appendChild(idEl);
    container.appendChild(header);
  }

  const metaLine = document.createElement("p");
  metaLine.className = "sp-panel-binary-meta";
  metaLine.textContent = mimeLabel + " · " + formatBytes(entry.size);
  container.appendChild(metaLine);

  if (isSVGMIME(entry.mimeType)) {
    const note = document.createElement("p");
    note.className = "sp-panel-binary-note";
    note.textContent = "SVG entries are served as downloads and never rendered inline.";
    container.appendChild(note);
  }

  const actions = document.createElement("div");
  actions.className = "sp-panel-binary-actions";
  if (isInlineImageMIME(entry.mimeType)) {
    const full = document.createElement("a");
    full.className = "btn-subtle sp-panel-download";
    full.href = rawURL;
    full.target = "_blank";
    full.rel = "noopener noreferrer";
    full.textContent = "Open full size";
    actions.appendChild(full);
  }
  const dl = document.createElement("a");
  dl.className = "btn-subtle sp-panel-download";
  dl.href = downloadURL;
  dl.setAttribute("download", "");
  dl.appendChild(makeDownloadIconSVG());
  const dlTxt = document.createElement("span");
  dlTxt.textContent = "Download";
  dl.appendChild(dlTxt);
  actions.appendChild(dl);
  container.appendChild(actions);
}

async function openScratchpadEntry(entry) {
  const agentId = currentAgent;
  if (!agentId) return;
  currentScratchpadEntry = entry;
  scratchpadOffset = 0;
  $("#scratchpad-error").hidden = true;
  $("#scratchpad-list-view").hidden = true;
  $("#scratchpad-viewer").hidden = false;
  $("#scratchpad-entry-title").textContent = entry.id + (entry.createdBy ? " · " + entry.createdBy : "");
  $("#scratchpad-matches").replaceChildren();
  $("#scratchpad-search-meta").hidden = true;
  $("#scratchpad-query").value = "";
  $("#scratchpad-more").hidden = true;

  if (entry.isBinary || isInlineImageMIME(entry.mimeType) || isSVGMIME(entry.mimeType)) {
    $("#scratchpad-search-form").hidden = true;
    $("#scratchpad-content").hidden = true;
    $("#scratchpad-content").textContent = "";
    renderScratchpadPanelBinary(agentId, entry);
    return;
  }
  $("#scratchpad-binary-view").hidden = true;
  $("#scratchpad-binary-view").replaceChildren();
  $("#scratchpad-content").hidden = false;
  $("#scratchpad-search-form").hidden = false;
  $("#scratchpad-content").textContent = "Loading…";
  await loadScratchpadRange(agentId, entry, 0, false);
}

async function loadScratchpadRange(agentId, entry, skipLines, append) {
  const url =
    "/api/agents/" +
    encodeURIComponent(agentId) +
    "/scratchpads/" +
    encodeURIComponent(entry.id) +
    "?skip_lines=" +
    encodeURIComponent(String(skipLines)) +
    "&num_lines=" +
    encodeURIComponent(String(SCRATCHPAD_PAGE_LINES));
  let res;
  try {
    res = await fetch(url, { credentials: "same-origin" });
  } catch (err) {
    if (currentAgent === agentId && currentScratchpadEntry && currentScratchpadEntry.id === entry.id) {
      $("#scratchpad-error").textContent = "Could not read entry: " + err.message;
      $("#scratchpad-error").hidden = false;
    }
    return;
  }
  if (currentAgent !== agentId || !currentScratchpadEntry || currentScratchpadEntry.id !== entry.id) return;
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    $("#scratchpad-error").textContent = "Could not read entry (" + res.status + ")";
    $("#scratchpad-error").hidden = false;
    return;
  }
  const data = await res.json();
  if (currentAgent !== agentId || !currentScratchpadEntry || currentScratchpadEntry.id !== entry.id) return;
  const text = data.text || "";
  if (append) {
    const existing = $("#scratchpad-content").textContent;
    $("#scratchpad-content").textContent = existing ? existing + "\n" + text : text;
  } else {
    $("#scratchpad-content").textContent = text;
  }
  const receivedLines = text === "" ? 0 : text.split("\n").length;
  scratchpadOffset = skipLines + receivedLines;
  const hasMore = entry.lines > 0 ? scratchpadOffset < entry.lines : receivedLines >= SCRATCHPAD_PAGE_LINES;
  $("#scratchpad-more").hidden = !hasMore;
}

function formatBytes(n) {
  if (typeof n !== "number" || n < 0) return "0 B";
  if (n < 1024) return n + " B";
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + " KB";
  return (n / (1024 * 1024)).toFixed(1) + " MB";
}

// Chrome / panel toggles
$("#menu-toggle").addEventListener("click", () => {
  setSettingsMenu($("#settings-menu").hidden);
});

document.addEventListener("click", (e) => {
  const menu = $("#settings-menu");
  const btn = $("#menu-toggle");
  if (!menu || menu.hidden) return;
  if (menu.contains(e.target) || (btn && btn.contains(e.target))) return;
  setSettingsMenu(false);
});

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    const menu = $("#settings-menu");
    if (menu && !menu.hidden) {
      e.preventDefault();
      setSettingsMenu(false, true);
    }
  }
});

$("#toggle-sidebar").addEventListener("click", () => {
  if (isMobile()) {
    setMobileSidebar(!$("#app").classList.contains("mobile-sidebar-open"));
  } else {
    const collapsed = $("#app").classList.toggle("sidebar-collapsed");
    if (collapsed) setSettingsMenu(false);
  }
});

$("#close-sidebar").addEventListener("click", () => {
  setSettingsMenu(false);
  if (isMobile()) {
    setMobileSidebar(false);
  } else {
    $("#app").classList.add("sidebar-collapsed");
  }
});

$("#toggle-scratchpad").addEventListener("click", () => {
  const next = !scratchpadOpen;
  setScratchpadPanel(next);
  if (next && currentAgent) loadScratchpads();
});

$("#close-scratchpad").addEventListener("click", () => setScratchpadPanel(false));

$("#scrim").addEventListener("click", () => {
  setMobileSidebar(false);
  setScratchpadPanel(false);
});

$("#refresh-history").addEventListener("click", () => {
  if (currentAgent) syncHistory(currentAgent, false);
});

$("#refresh-scratchpad").addEventListener("click", () => loadScratchpads());
$("#back-to-scratchpads").addEventListener("click", () => showScratchpadListView());

$("#scratchpad-more").addEventListener("click", () => {
  if (currentAgent && currentScratchpadEntry) {
    loadScratchpadRange(currentAgent, currentScratchpadEntry, scratchpadOffset, true);
  }
});

$("#scratchpad-search-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const agentId = currentAgent;
  const entry = currentScratchpadEntry;
  const q = $("#scratchpad-query").value.trim();
  if (!agentId || !entry || !q) return;

  $("#scratchpad-error").hidden = true;
  $("#scratchpad-matches").replaceChildren();
  $("#scratchpad-search-meta").textContent = "Searching…";
  $("#scratchpad-search-meta").hidden = false;

  const url =
    "/api/agents/" +
    encodeURIComponent(agentId) +
    "/scratchpads/" +
    encodeURIComponent(entry.id) +
    "/search?q=" +
    encodeURIComponent(q) +
    "&case_sensitive=false";
  let res;
  try {
    res = await fetch(url, { credentials: "same-origin" });
  } catch (err) {
    if (currentAgent === agentId) {
      $("#scratchpad-search-meta").hidden = true;
      $("#scratchpad-error").textContent = "Search failed: " + err.message;
      $("#scratchpad-error").hidden = false;
    }
    return;
  }
  if (currentAgent !== agentId || !currentScratchpadEntry || currentScratchpadEntry.id !== entry.id) return;
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    $("#scratchpad-search-meta").hidden = true;
    $("#scratchpad-error").textContent = "Search failed (" + res.status + ")";
    $("#scratchpad-error").hidden = false;
    return;
  }
  const data = await res.json();
  if (currentAgent !== agentId || !currentScratchpadEntry || currentScratchpadEntry.id !== entry.id) return;
  const matches = data.matches || [];
  $("#scratchpad-search-meta").textContent =
    data.totalMatches + " match" + (data.totalMatches === 1 ? "" : "es") + ' for "' + q + '"';
  const ul = $("#scratchpad-matches");
  ul.replaceChildren();
  for (const m of matches) {
    const li = document.createElement("li");
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "sp-match";
    btn.textContent = "L" + m.line + ": " + m.text;
    btn.addEventListener("click", () => loadScratchpadRange(agentId, entry, m.skipLines, false));
    li.appendChild(btn);
    ul.appendChild(li);
  }
});

$("#login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const token = $("#token").value;
  $("#token").value = "";
  $("#login-error").hidden = true;

  let res;
  try {
    res = await fetch("/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token }),
      credentials: "same-origin",
    });
  } catch (err) {
    $("#login-error").textContent = "Could not reach the server: " + err.message;
    $("#login-error").hidden = false;
    return;
  }

  if (!res.ok) {
    $("#login-error").textContent =
      res.status === 429 ? "Too many attempts. Wait a bit and try again." : "Wrong token.";
    $("#login-error").hidden = false;
    return;
  }
  loadAgents();
});

$("#logout").addEventListener("click", async () => {
  isLoggedIn = false;
  stopBusyPolling();
  stopSessionWatch();
  await fetch("/logout", { method: "POST", credentials: "same-origin" });
  location.reload();
});

window.addEventListener("resize", updateScrim);

// Keep composer anchored above the virtual keyboard in iOS standalone PWA mode.
function syncVisualViewport() {
  if (!window.visualViewport) return;
  document.documentElement.style.setProperty("--vv-height", Math.round(window.visualViewport.height) + "px");
}
if (window.visualViewport) {
  window.visualViewport.addEventListener("resize", syncVisualViewport);
  syncVisualViewport();
}

// PWA Service Worker & Web Push Notifications (secure contexts only).
function isIOSDevice() {
  const ua = navigator.userAgent || "";
  return /iPad|iPhone|iPod/.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
}

function isStandaloneMode() {
  return window.matchMedia("(display-mode: standalone)").matches || window.navigator.standalone === true;
}

function setNotifyHint(text, cls = "") {
  const el = $("#notify-hint");
  el.textContent = text || "";
  el.className = "notify-hint" + (cls ? " " + cls : "");
  el.hidden = !text;
}

function setNotifyUI(subscribed, enabled, label) {
  const toggle = $("#notify-toggle");
  const actions = $("#notify-actions");
  toggle.disabled = !enabled;
  toggle.setAttribute("aria-pressed", subscribed ? "true" : "false");
  toggle.textContent = label || (subscribed ? "On" : "Off");
  actions.hidden = !subscribed;
}

function urlBase64ToUint8Array(base64String) {
  const pad = "=".repeat((4 - (base64String.length % 4)) % 4);
  const b64 = (base64String + pad).replaceAll("-", "+").replaceAll("_", "/");
  const raw = atob(b64);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) {
    out[i] = raw.charCodeAt(i);
  }
  return out;
}

function arrayBufferToBase64URL(buf) {
  const bytes = new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i++) {
    bin += String.fromCharCode(bytes[i]);
  }
  return btoa(bin).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

function defaultDeviceLabel() {
  const ua = navigator.userAgent || "";
  if (/iPhone/i.test(ua)) return "iPhone";
  if (/iPad/i.test(ua)) return "iPad";
  if (/Android/i.test(ua)) return "Android";
  if (/Mac/i.test(ua)) return "Mac";
  if (/Linux/i.test(ua)) return "Linux";
  if (/Windows/i.test(ua)) return "Windows";
  return "Browser";
}

function registerServiceWorkerIfSecure() {
  if (!window.isSecureContext || !("serviceWorker" in navigator)) {
    return null;
  }
  navigator.serviceWorker.addEventListener("message", (event) => {
    const msg = event.data;
    if (msg && msg.type === "open-agent" && typeof msg.agentId === "string" && msg.agentId) {
      if (agentsCache.some((a) => a.id === msg.agentId)) {
        openAgent(msg.agentId);
      }
    }
  });
  return navigator.serviceWorker
    .register("/sw.js", { scope: "/" })
    .then((reg) => {
      swRegistration = reg;
      return reg;
    })
    .catch(() => null);
}

const swReadyPromise = registerServiceWorkerIfSecure();

async function initNotifications() {
  if (!window.isSecureContext) {
    setNotifyUI(false, false, "Off");
    setNotifyHint("HTTPS required for push.");
    return;
  }
  if (isIOSDevice() && !isStandaloneMode()) {
    setNotifyUI(false, false, "Off");
    setNotifyHint("Install to Home Screen for push notifications.");
    return;
  }
  if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) {
    setNotifyUI(false, false, "Off");
    setNotifyHint("Push not supported in this browser.");
    return;
  }

  let res;
  try {
    res = await fetch("/api/push/config", { credentials: "same-origin" });
  } catch {
    setNotifyUI(false, false, "Off");
    setNotifyHint("Could not check push config.");
    return;
  }
  if (!res.ok) {
    setNotifyUI(false, false, "Off");
    setNotifyHint("Push unavailable.");
    return;
  }
  pushConfig = await res.json();
  if (!pushConfig.enabled || !pushConfig.vapidPublicKey) {
    setNotifyUI(false, false, "Off");
    setNotifyHint("Push not configured on server.");
    return;
  }
  if (Notification.permission === "denied") {
    setNotifyUI(false, false, "Blocked");
    setNotifyHint("Blocked in browser settings.", "err");
    return;
  }

  try {
    const reg = swRegistration || (swReadyPromise ? await swReadyPromise : await navigator.serviceWorker.ready);
    swRegistration = reg;
    const sub = reg && reg.pushManager ? await reg.pushManager.getSubscription() : null;
    if (sub) {
      saveStoredPushEndpoint(sub.endpoint);
      setNotifyUI(true, true, "On");
      setNotifyHint("");
    } else {
      saveStoredPushEndpoint("");
      setNotifyUI(false, true, "Off");
      setNotifyHint("");
    }
  } catch {
    setNotifyUI(false, true, "Off");
    setNotifyHint("");
  }
}

$("#notify-toggle").addEventListener("click", async () => {
  if (!window.isSecureContext || !pushConfig.enabled || !pushConfig.vapidPublicKey) return;
  const toggle = $("#notify-toggle");
  const isCurrentlyOn = toggle.getAttribute("aria-pressed") === "true";
  toggle.disabled = true;
  setNotifyHint("");

  try {
    const reg = swRegistration || (swReadyPromise ? await swReadyPromise : await navigator.serviceWorker.ready);
    if (!reg || !reg.pushManager) {
      setNotifyUI(false, false, "Off");
      setNotifyHint("Service worker unavailable.", "err");
      return;
    }

    if (isCurrentlyOn) {
      const sub = await reg.pushManager.getSubscription();
      const endpoint = sub ? sub.endpoint : activePushEndpoint;
      if (sub) {
        await sub.unsubscribe();
      }
      if (endpoint) {
        await fetch("/api/push/subscribe", {
          method: "DELETE",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ endpoint }),
          credentials: "same-origin",
        });
      }
      saveStoredPushEndpoint("");
      setNotifyUI(false, true, "Off");
      setNotifyHint("Notifications disabled.");
      return;
    }

    // Ask for Notification permission ONLY inside a user tap.
    const perm = await Notification.requestPermission();
    if (perm !== "granted") {
      setNotifyUI(false, perm !== "denied", perm === "denied" ? "Blocked" : "Off");
      setNotifyHint(perm === "denied" ? "Blocked in browser settings." : "Permission dismissed.", "err");
      return;
    }

    let sub = await reg.pushManager.getSubscription();
    if (!sub) {
      sub = await reg.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: urlBase64ToUint8Array(pushConfig.vapidPublicKey),
      });
    }
    const p256dhBuf = sub.getKey("p256dh");
    const authBuf = sub.getKey("auth");
    if (!p256dhBuf || !authBuf) {
      throw new Error("Browser returned incomplete push keys");
    }

    const res = await fetch("/api/push/subscribe", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        endpoint: sub.endpoint,
        keys: {
          p256dh: arrayBufferToBase64URL(p256dhBuf),
          auth: arrayBufferToBase64URL(authBuf),
        },
        label: defaultDeviceLabel(),
      }),
      credentials: "same-origin",
    });
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok) {
      throw new Error("Subscribe failed (" + res.status + ")");
    }
    saveStoredPushEndpoint(sub.endpoint);
    setNotifyUI(true, true, "On");
    setNotifyHint("Subscribed on this device.", "ok");
  } catch (err) {
    setNotifyUI(false, true, "Off");
    setNotifyHint("Could not update notifications: " + err.message, "err");
  }
});

$("#notify-test").addEventListener("click", async () => {
  const btn = $("#notify-test");
  btn.disabled = true;
  setNotifyHint("Sending test…");
  try {
    const res = await fetch("/api/push/test", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        endpoint: activePushEndpoint || "",
        agentId: currentAgent || "",
      }),
      credentials: "same-origin",
    });
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok) {
      setNotifyHint("Test failed (" + res.status + ")", "err");
      return;
    }
    const data = await res.json();
    if (data.sent > 0) {
      setNotifyHint("Test notification sent.", "ok");
    } else if (data.pruned > 0) {
      saveStoredPushEndpoint("");
      setNotifyUI(false, true, "Off");
      setNotifyHint("Subscription expired; please re-enable.", "err");
    } else {
      const msg = Array.isArray(data.errors) && data.errors.length ? data.errors[0] : "No delivery";
      setNotifyHint("Test failed: " + msg, "err");
    }
  } catch (err) {
    setNotifyHint("Test failed: " + err.message, "err");
  } finally {
    btn.disabled = false;
  }
});

// readEvents parses a "data: <json>\n\n"-framed stream (SSE framing, read by hand
// because a POST body means the native EventSource API cannot be used here).
async function readEvents(body, onEvent) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  const drain = (flushAll) => {
    let idx;
    while ((idx = buf.indexOf("\n\n")) !== -1) {
      const frame = buf.slice(0, idx);
      buf = buf.slice(idx + 2);
      emitFrame(frame, onEvent);
    }
    if (flushAll && buf.trim() !== "") {
      emitFrame(buf, onEvent);
      buf = "";
    }
  };
  for (;;) {
    const { value, done } = await reader.read();
    if (done) {
      buf += decoder.decode();
      drain(true);
      return;
    }
    buf += decoder.decode(value, { stream: true }).replaceAll("\r\n", "\n");
    drain(false);
  }
}

function emitFrame(frame, onEvent) {
  for (const line of frame.split("\n")) {
    if (!line.startsWith("data: ")) continue;
    try {
      onEvent(JSON.parse(line.slice("data: ".length)));
    } catch {
      // A malformed frame is dropped rather than breaking the whole stream.
    }
  }
}

loadAgents();
