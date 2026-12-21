// Vanilla JS, no framework, no build step. Talks only to this gateway's own routes -
// never directly to wackypub.
"use strict";

const $ = (sel) => document.querySelector(sel);

const MAX_MEDIA_BYTES = 10 * 1024 * 1024;
const SCRATCHPAD_PAGE_LINES = 200;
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
let localStreamHasText = false;
let localStreamSince = "";
let pinnedAgents = loadPinnedAgents();
let currentAgent = null;
let lastSeq = 0;
let loadedTurns = [];
let streamAbort = null;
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

function setMobileSidebar(open) {
  $("#app").classList.toggle("mobile-sidebar-open", open);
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
  isLoggedIn = false;
  stopBusyPolling();
  busyAgents = {};
  localStreamAgent = null;
  localStreamHasText = false;
  localStreamSince = "";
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

function formatBusyTooltip(sinceISO) {
  if (!sinceISO) return "Busy";
  const ts = Date.parse(sinceISO);
  if (!Number.isFinite(ts)) return "Busy";
  const secs = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (secs < 5) return "Busy";
  if (secs < 60) return "Busy for " + secs + "s";
  const mins = Math.floor(secs / 60);
  if (mins < 60) return "Busy for " + mins + "m";
  const hrs = Math.floor(mins / 60);
  const rem = mins % 60;
  return "Busy for " + hrs + "h" + (rem > 0 ? " " + rem + "m" : "");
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
  if (localStreamAgent === currentAgent) {
    return !localStreamHasText;
  }
  return isAgentBusy(currentAgent);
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
    updateBusyUI();
    if (watched && localStreamAgent !== watched && prevServerBusy !== nextServerBusy) {
      await syncHistory(watched, false);
    }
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
  } else if (isLoggedIn) {
    startBusyPolling();
  }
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

async function openAgent(id) {
  if (streamAbort) streamAbort.abort();
  localStreamAgent = null;
  localStreamHasText = false;
  localStreamSince = "";
  currentAgent = id;
  lastSeq = 0;
  loadedTurns = [];
  currentScratchpadEntry = null;
  highlightActiveAgent();
  if (isMobile()) setMobileSidebar(false);

  const info = agentsCache.find((a) => a.id === id);
  $("#chat-agent-name").textContent = id;
  $("#chat-agent-meta").textContent = info
    ? info.sessionTurns + " turn" + (info.sessionTurns === 1 ? "" : "s") + (info.skills && info.skills.length ? " · " + info.skills.length + " skills" : "")
    : "";
  $("#refresh-history").hidden = false;
  $("#toggle-scratchpad").hidden = false;
  $("#empty-state").hidden = true;
  $("#chat-area").hidden = false;
  $("#transcript").replaceChildren();
  $("#send-error").hidden = true;
  setSending(false);
  updateBusyUI();
  resizeComposer();

  if (scratchpadOpen) {
    loadScratchpads();
  }
  await syncHistory(id, false);
  updateBusyUI();
}

async function syncHistory(id, replaceOptimistic) {
  const qs = lastSeq > 0 ? "?after_seq=" + encodeURIComponent(String(lastSeq)) : "";
  let res;
  try {
    res = await fetch("/api/agents/" + encodeURIComponent(id) + "/history" + qs, { credentials: "same-origin" });
  } catch (err) {
    if (currentAgent === id && !replaceOptimistic) appendNote("Could not load history: " + err.message);
    return;
  }
  if (currentAgent !== id) return;
  if (res.status === 401) {
    showLogin();
    return;
  }
  if (!res.ok) {
    if (!replaceOptimistic) appendNote("Could not load history (" + res.status + ")");
    return;
  }
  const turns = await res.json();
  if (currentAgent !== id) return;
  if (replaceOptimistic && turns.length > 0) {
    for (const el of $("#transcript").querySelectorAll('[data-optimistic="1"]')) {
      el.remove();
    }
  }
  if (turns.length === 0) return;

  const isIncremental = loadedTurns.length > 0;
  for (const turn of turns) {
    loadedTurns.push(turn);
    if (typeof turn.seq === "number" && turn.seq > lastSeq) {
      lastSeq = turn.seq;
    }
  }
  if (isIncremental) {
    renderTranscriptItems(turns, true);
  } else {
    renderTranscriptItems(loadedTurns, false);
  }
  scrollTranscriptToBottom();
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
  body.textContent = bodyText || "(no details)";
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
    pre.textContent = tool.args;
    details.appendChild(lbl);
    details.appendChild(pre);
  }
  if (tool.result) {
    const lbl = document.createElement("div");
    lbl.className = "tool-section-label";
    lbl.textContent = "Result";
    const pre = document.createElement("pre");
    pre.className = "tool-section-pre";
    pre.textContent = tool.result;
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
function renderTranscriptItems(turns, appendOnly) {
  const ul = $("#transcript");
  if (!appendOnly) ul.replaceChildren();

  let modelBlock = null;
  let pendingTools = [];

  const flushTools = () => {
    if (pendingTools.length === 0) return;
    ensureModelBlock();
    modelBlock.appendChild(makeToolRunElement(pendingTools));
    pendingTools = [];
  };

  const ensureModelBlock = () => {
    if (!modelBlock) {
      modelBlock = document.createElement("li");
      modelBlock.className = "turn-model";
      ul.appendChild(modelBlock);
    }
  };

  const closeModelBlock = () => {
    flushTools();
    if (modelBlock && modelBlock.childElementCount === 0) {
      modelBlock.remove();
    }
    modelBlock = null;
  };

  const attachToolResult = (part) => {
    // Pair with an unmatched tool call in the active run (prefer exact ID match, else name).
    let match = null;
    if (part.id) {
      match = pendingTools.find((t) => t.id === part.id && !t.hasResult);
    }
    if (!match && part.name) {
      match = pendingTools.find((t) => t.name === part.name && !t.hasResult);
    }
    if (match) {
      match.result = part.detail || "";
      match.hasResult = true;
      return;
    }
    // Orphan result with no preceding call in this batch.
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
          bubble.textContent = textBits.join("\n");
          li.appendChild(bubble);
        }
      } else if (turn.text) {
        const bubble = document.createElement("div");
        bubble.className = "user-bubble";
        bubble.textContent = turn.text;
        li.appendChild(bubble);
      }
      if (li.childElementCount > 0) ul.appendChild(li);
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
          renderProse(prose, p.text);
          modelBlock.appendChild(prose);
        }
      }
    } else if (turn.text) {
      flushTools();
      const prose = document.createElement("div");
      prose.className = "prose";
      renderProse(prose, turn.text);
      modelBlock.appendChild(prose);
    }
  }
  closeModelBlock();
  updateTypingIndicator();
}

function appendUserBubble(text, optimistic) {
  const li = document.createElement("li");
  li.className = "turn-user";
  if (optimistic) li.dataset.optimistic = "1";
  const bubble = document.createElement("div");
  bubble.className = "user-bubble";
  bubble.textContent = text;
  li.appendChild(bubble);
  $("#transcript").appendChild(li);
  scrollTranscriptToBottom();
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
  $("#transcript").appendChild(li);
  scrollTranscriptToBottom();
  return { li, activity, prose };
}

function appendNote(text, optimistic = false) {
  const li = document.createElement("li");
  li.className = "turn-note";
  if (optimistic) li.dataset.optimistic = "1";
  li.textContent = text;
  $("#transcript").appendChild(li);
  scrollTranscriptToBottom();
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
      code.textContent = codeLines.join("\n");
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
      parent.appendChild(document.createTextNode(text.slice(last, m.index)));
    }
    const tok = m[0];
    if (tok.startsWith("`")) {
      const el = document.createElement("code");
      el.textContent = tok.slice(1, -1);
      parent.appendChild(el);
    } else if (tok.startsWith("**")) {
      const el = document.createElement("strong");
      el.textContent = tok.slice(2, -2);
      parent.appendChild(el);
    } else {
      const el = document.createElement("em");
      el.textContent = tok.slice(1, -1);
      parent.appendChild(el);
    }
    last = re.lastIndex;
  }
  if (last < text.length) {
    parent.appendChild(document.createTextNode(text.slice(last)));
  }
}

function resizeComposer() {
  const ta = $("#message");
  ta.style.height = "auto";
  ta.style.height = Math.min(ta.scrollHeight, 180) + "px";
}

function setSending(sending) {
  $("#send-button").hidden = sending;
  $("#send-button").disabled = sending;
  $("#attach-button").disabled = sending;
  $("#cancel-button").hidden = !sending;
  $("#cancel-button").disabled = false;
  $("#message").disabled = sending;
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

$("#send-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const message = $("#message").value.trim();
  const agentId = currentAgent;
  if (!message || !agentId) return;
  $("#message").value = "";
  resizeComposer();
  $("#send-error").hidden = true;
  appendUserBubble(message, true);
  const modelTurn = appendStreamingModelTurn();
  const liveTools = [];
  let streamText = "";
  localStreamAgent = agentId;
  localStreamHasText = false;
  localStreamSince = new Date().toISOString();
  setSending(true);
  updateBusyUI();

  const rerenderLiveTools = () => {
    modelTurn.activity.replaceChildren();
    if (liveTools.length > 0) {
      modelTurn.activity.appendChild(makeToolRunElement(liveTools));
    }
  };

  const ac = new AbortController();
  streamAbort = ac;
  let sawTerminal = false;
  let sawDone = false;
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
    if (res.status === 401) {
      showLogin();
      return;
    }
    if (!res.ok || !res.body) {
      appendNote("Request failed (" + res.status + ")", true);
      sawTerminal = true;
      return;
    }
    await readEvents(res.body, (ev) => {
      switch (ev.type) {
        case "text":
          streamText += ev.text;
          if (ev.text && !localStreamHasText) {
            localStreamHasText = true;
            updateTypingIndicator();
          }
          renderProse(modelTurn.prose, streamText);
          break;
        case "tool_call":
          liveTools.push({
            id: ev.callId || "",
            name: ev.tool || "tool",
            args: ev.summary || "",
            result: "",
            status: "running",
            hasResult: false,
          });
          rerenderLiveTools();
          break;
        case "tool_update": {
          let target = ev.callId ? liveTools.find((t) => t.id === ev.callId) : null;
          if (!target) {
            target = liveTools.find((t) => t.name === (ev.tool || "tool") && !t.hasResult);
          }
          if (target) {
            target.status = ev.status || "completed";
            target.result = ev.summary || "";
            target.hasResult = true;
          } else {
            liveTools.push({
              id: ev.callId || "",
              name: ev.tool || "tool",
              args: "",
              result: ev.summary || "",
              status: ev.status || "completed",
              hasResult: true,
            });
          }
          rerenderLiveTools();
          break;
        }
        case "warning":
          appendNote("warning: " + ev.text, true);
          break;
        case "cancelled":
          sawTerminal = true;
          appendNote("Turn cancelled.");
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
    if (streamAbort === ac) {
      streamAbort = null;
      localStreamAgent = null;
      localStreamHasText = false;
      localStreamSince = "";
      setSending(false);
      updateBusyUI();
    }
    if (sawDone && currentAgent === agentId) {
      await syncHistory(agentId, true);
    }
    pollBusy();
  }
});

$("#cancel-button").addEventListener("click", async () => {
  const agentId = currentAgent;
  const ac = streamAbort;
  if (!agentId) return;
  $("#cancel-button").disabled = true;
  let fallback = null;
  if (ac) {
    fallback = setTimeout(() => {
      if (streamAbort === ac) ac.abort();
    }, 3000);
    ac.signal.addEventListener("abort", () => clearTimeout(fallback), { once: true });
  }
  try {
    const res = await fetch("/api/agents/" + encodeURIComponent(agentId) + "/cancel", {
      method: "POST",
      credentials: "same-origin",
    });
    if (!res.ok && ac && streamAbort === ac) {
      ac.abort();
    }
  } catch {
    if (ac && streamAbort === ac) ac.abort();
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
      loadedTurns.push(attTurn);
      renderTranscriptItems([attTurn], true);
      scrollTranscriptToBottom();
      if (typeof data.seq === "number" && data.seq > lastSeq) {
        lastSeq = data.seq;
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
    sizeSpan.textContent = e.isBinary ? "binary" : e.lines + " lines";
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
  $("#scratchpad-content").textContent = "";
  $("#scratchpad-matches").replaceChildren();
  $("#scratchpad-search-meta").hidden = true;
  $("#scratchpad-query").value = "";
  $("#scratchpad-more").hidden = true;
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

  if (entry.isBinary) {
    $("#scratchpad-search-form").hidden = true;
    $("#scratchpad-content").textContent =
      "(binary entry: " + (entry.mimeType || "unknown") + ", " + formatBytes(entry.size) + " — not viewable as text)";
    return;
  }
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
$("#toggle-sidebar").addEventListener("click", () => {
  if (isMobile()) {
    setMobileSidebar(!$("#app").classList.contains("mobile-sidebar-open"));
  } else {
    $("#app").classList.toggle("sidebar-collapsed");
  }
});

$("#close-sidebar").addEventListener("click", () => {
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
