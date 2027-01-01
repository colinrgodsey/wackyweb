// Regression test for internal/webassets/static/app.js: replays synthetic
// event sequences for page-sent turns (early-stop compaction, single-reply
// streaming, and multi-round tool execution) and checks that every stored turn
// appears once live and after reload while live text, running tools, and
// typing dots stay visible between stored turns until the turn finishes.
//
// The synthetic turn (stored turns seq 12..18) is one message sent from the
// page: a model turn with thinking, text and two read_file calls, the two tool
// results, the early-stop text, the compaction notice, the continuation user
// turn, and the reply after the compaction. Before the fix, the stored turns
// were drawn and the live bubble under them filled again with the tool results
// and the early-stop text while the turn kept running.
//
// app.js runs in a vm context against the small DOM shim below; the watch SSE,
// the local /turns stream and /history are driven event by event.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const appSource = fs.readFileSync(path.join(here, "static", "app.js"), "utf8");

// ---------------------------------------------------------------- tiny DOM

const listenersOf = (el) => {
  if (!el.listeners) el.listeners = new Map();
  return el.listeners;
};

class TextNode {
  constructor(text) {
    this.nodeType = 3;
    this.textContent = text;
    this.parentNode = null;
  }
  cloneNode() {
    return new TextNode(this.textContent);
  }
}

class ClassList {
  constructor(el) {
    this.el = el;
  }
  values() {
    return (this.el.className || "").split(/\s+/).filter(Boolean);
  }
  add(...names) {
    const set = new Set(this.values());
    for (const n of names) if (n) set.add(n);
    this.el.className = [...set].join(" ");
  }
  remove(...names) {
    const set = new Set(this.values());
    for (const n of names) set.delete(n);
    this.el.className = [...set].join(" ");
  }
  contains(name) {
    return this.values().includes(name);
  }
  toggle(name, force) {
    const want = force === undefined ? !this.contains(name) : !!force;
    if (want) this.add(name);
    else this.remove(name);
    return want;
  }
}

class El {
  constructor(doc, tag) {
    this.ownerDocument = doc;
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.parentNode = null;
    this.dataset = {};
    this.attrs = {};
    this.className = "";
    this.classList = new ClassList(this);
    this.style = { setProperty() {} };
    this.listeners = new Map();
    this.hidden = false;
    this.disabled = false;
    this.value = "";
    this.checked = false;
    this.title = "";
    this.type = "";
    this.src = "";
    this.href = "";
    this.scrollTop = 0;
    this.scrollHeight = 0;
    this.clientHeight = 0;
  }
  cloneNode(deep) {
    const copy = new El(this.ownerDocument, this.tagName);
    copy.className = this.className;
    copy.attrs = { ...this.attrs };
    copy.dataset = { ...this.dataset };
    if (deep) for (const c of this.children) copy.appendChild(c.cloneNode(true));
    return copy;
  }
  get id() {
    return this.attrs.id || "";
  }
  set id(v) {
    this.attrs.id = String(v);
  }
  get textContent() {
    let out = "";
    for (const c of this.children) out += c.textContent || "";
    return out;
  }
  set textContent(v) {
    for (const c of this.children) c.parentNode = null;
    this.children = [];
    const s = v == null ? "" : String(v);
    if (s !== "") {
      const t = new TextNode(s);
      t.parentNode = this;
      this.children.push(t);
    }
  }
  get childElementCount() {
    let n = 0;
    for (const c of this.children) if (c.nodeType === 1) n++;
    return n;
  }
  get firstChild() {
    return this.children[0] || null;
  }
  get firstElementChild() {
    return this.children.find((c) => c.nodeType === 1) || null;
  }
  get isConnected() {
    let n = this;
    while (n) {
      if (n === this.ownerDocument.documentElement) return true;
      n = n.parentNode;
    }
    return false;
  }
  appendChild(child) {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  append(...nodes) {
    for (const n of nodes) this.appendChild(typeof n === "string" ? new TextNode(n) : n);
  }
  insertAdjacentElement(position, node) {
    if (position === "afterend") {
      const idx = this.parentNode.children.indexOf(this);
      if (idx < 0) return;
      this.parentNode.insertBefore(node, this.parentNode.children[idx + 1] || null);
    } else if (position === "beforeend") {
      this.appendChild(node);
    } else if (position === "afterbegin") {
      this.insertBefore(node, this.children[0] || null);
    }
  }
  insertBefore(node, ref) {
    if (!ref) return this.appendChild(node);
    const i = this.children.indexOf(ref);
    if (i === -1) return this.appendChild(node);
    if (node.parentNode) node.parentNode.removeChild(node);
    node.parentNode = this;
    this.children.splice(i, 0, node);
    return node;
  }
  removeChild(child) {
    const i = this.children.indexOf(child);
    if (i >= 0) {
      this.children.splice(i, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChildren(...nodes) {
    for (const c of this.children) c.parentNode = null;
    this.children = [];
    for (const n of nodes) this.appendChild(typeof n === "string" ? new TextNode(n) : n);
  }
  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }
  replaceWith(node) {
    const p = this.parentNode;
    if (!p) return;
    const i = p.children.indexOf(this);
    if (i < 0) return;
    p.children[i] = node;
    node.parentNode = p;
    this.parentNode = null;
  }
  setAttribute(k, v) {
    if (k === "class") this.className = String(v);
    else this.attrs[k] = String(v);
  }
  getAttribute(k) {
    if (k === "class") return this.className;
    return k in this.attrs ? this.attrs[k] : null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
  }
  addEventListener(type, fn) {
    const m = listenersOf(this);
    if (!m.has(type)) m.set(type, []);
    m.get(type).push(fn);
  }
  removeEventListener(type, fn) {
    const l = listenersOf(this).get(type);
    if (l) {
      const i = l.indexOf(fn);
      if (i >= 0) l.splice(i, 1);
    }
  }
  fire(type, event) {
    const out = [];
    for (const fn of listenersOf(this).get(type) || []) out.push(fn(event));
    return Promise.all(out);
  }
  focus() {}
  blur() {}
  scrollIntoView() {}
  closest(sel) {
    let n = this;
    while (n && n.nodeType === 1) {
      if (matchSelector(n, sel, null)) return n;
      n = n.parentNode;
    }
    return null;
  }
  querySelector(sel) {
    return queryAll(this, sel)[0] || null;
  }
  querySelectorAll(sel) {
    return queryAll(this, sel);
  }
}

function splitSelectorList(sel) {
  const out = [];
  let depth = 0;
  let cur = "";
  for (const ch of sel) {
    if (ch === "[" || ch === "(") depth++;
    if (ch === "]" || ch === ")") depth--;
    if (ch === "," && depth === 0) {
      out.push(cur);
      cur = "";
    } else cur += ch;
  }
  if (cur.trim()) out.push(cur);
  return out.map((s) => s.trim()).filter(Boolean);
}

function tokenizeSelector(sel) {
  const parts = sel.replace(/\s*>\s*/g, " > ").trim().split(/\s+/);
  const tokens = [];
  let comb = null;
  for (const p of parts) {
    if (p === ">") {
      comb = ">";
      continue;
    }
    tokens.push({ comb: tokens.length ? comb || " " : null, simple: p });
    comb = null;
  }
  return tokens;
}

function matchesSimple(el, simple, scopeEl) {
  if (el.nodeType !== 1) return false;
  let s = simple;
  const notM = s.match(/:not\(([^)]+)\)/);
  if (notM) {
    if (matchesSimple(el, notM[1], null)) return false;
    s = s.replace(notM[0], "");
  }
  if (s.includes(":scope")) {
    if (el !== scopeEl) return false;
    s = s.replace(":scope", "");
  }
  if (s.includes(":disabled")) {
    if (!el.disabled) return false;
    s = s.replace(":disabled", "");
  }
  const tagM = s.match(/^[a-zA-Z][a-zA-Z0-9-]*/);
  if (tagM) {
    if (el.tagName !== tagM[0].toUpperCase()) return false;
    s = s.slice(tagM[0].length);
  }
  for (const m of s.matchAll(/#([A-Za-z0-9_-]+)/g)) {
    if ((el.attrs.id || "") !== m[1]) return false;
  }
  for (const m of s.matchAll(/\.([A-Za-z0-9_-]+)/g)) {
    if (!el.classList.contains(m[1])) return false;
  }
  for (const m of s.matchAll(/\[([A-Za-z0-9_-]+)(?:="([^"]*)")?\]/g)) {
    const attr = m[1];
    const want = m[2];
    let got;
    if (attr.startsWith("data-")) {
      const key = attr.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      got = el.dataset[key];
    } else {
      got = el.attrs[attr];
    }
    if (want === undefined) {
      if (got === undefined) return false;
    } else if (String(got) !== want) return false;
  }
  return true;
}

function matchTokens(el, tokens, i, scopeEl) {
  if (!matchesSimple(el, tokens[i].simple, scopeEl)) return false;
  if (i === 0) return true;
  const comb = tokens[i].comb;
  if (comb === ">") {
    const p = el.parentNode;
    return !!(p && p.nodeType === 1 && matchTokens(p, tokens, i - 1, scopeEl));
  }
  let p = el.parentNode;
  while (p && p.nodeType === 1) {
    if (matchTokens(p, tokens, i - 1, scopeEl)) return true;
    p = p.parentNode;
  }
  return false;
}

function matchSelector(el, sel, scopeEl) {
  for (const group of splitSelectorList(sel)) {
    const tokens = tokenizeSelector(group);
    if (tokens.length && matchTokens(el, tokens, tokens.length - 1, scopeEl)) return true;
  }
  return false;
}

function queryAll(root, sel) {
  const out = [];
  const walk = (node) => {
    for (const c of node.children) {
      if (c.nodeType !== 1) continue;
      if (matchSelector(c, sel, root)) out.push(c);
      walk(c);
    }
  };
  walk(root);
  return out;
}

function makeDocument() {
  const doc = {
    hidden: false,
    visibilityState: "visible",
    listeners: new Map(),
    _byId: new Map(),
    documentElement: null,
    body: null,
  };
  doc.documentElement = new El(doc, "html");
  doc.body = new El(doc, "body");
  doc.documentElement.appendChild(doc.body);
  doc.createElement = (tag) => new El(doc, tag);
  doc.createTextNode = (t) => new TextNode(t);
  doc.addEventListener = (type, fn) => {
    if (!doc.listeners.has(type)) doc.listeners.set(type, []);
    doc.listeners.get(type).push(fn);
  };
  doc.querySelector = (sel) => {
    const idOnly = sel.match(/^#([A-Za-z0-9_-]+)$/);
    if (idOnly) {
      const id = idOnly[1];
      const found = queryAll(doc.documentElement, sel)[0];
      if (found) return found;
      // app.js adds and removes the typing row itself; a missing one is null.
      if (id === "typing-indicator") return null;
      if (!doc._byId.has(id)) {
        const el = new El(doc, id.endsWith("-tpl") ? "template" : "div");
        el.attrs.id = id;
        if (id.endsWith("-tpl")) {
          el.content = new El(doc, "fragment");
          el.content.appendChild(new El(doc, "svg"));
        }
        doc._byId.set(id, el);
        doc.body.appendChild(el);
      }
      return doc._byId.get(id);
    }
    return queryAll(doc.documentElement, sel)[0] || null;
  };
  doc.querySelectorAll = (sel) => queryAll(doc.documentElement, sel);
  return doc;
}

// ------------------------------------------------------------- stream model

class Channel {
  constructor() {
    this.queue = [];
    this.waiting = null;
    this.closed = false;
    this.enc = new TextEncoder();
  }
  pushEvent(obj) {
    const bytes = this.enc.encode("data: " + JSON.stringify(obj) + "\n\n");
    if (this.waiting) {
      const w = this.waiting;
      this.waiting = null;
      w({ value: bytes, done: false });
    } else this.queue.push(bytes);
  }
  close() {
    this.closed = true;
    if (this.waiting) {
      const w = this.waiting;
      this.waiting = null;
      w({ value: undefined, done: true });
    } else this.queue.push(null);
  }
  body() {
    return {
      getReader: () => ({
        read: () => {
          if (this.queue.length) {
            const v = this.queue.shift();
            if (v === null) return Promise.resolve({ value: undefined, done: true });
            return Promise.resolve({ value: v, done: false });
          }
          if (this.closed) return Promise.resolve({ value: undefined, done: true });
          return new Promise((res) => {
            this.waiting = res;
          });
        },
        cancel: () => {
          this.closed = true;
          return Promise.resolve();
        },
      }),
    };
  }
}

const jsonResponse = (obj) => ({
  ok: true,
  status: 200,
  json: async () => obj,
  text: async () => JSON.stringify(obj),
});

// ---------------------------------------------------------- synthetic events

// Neutral synthetic events with generic tool and file names.
const FIRST_TEXT = "I'll add a short note about long-running work to the project notes.";
const STOP_TEXT = "[Turn stopped early to allow session compaction.]";
const NOTICE_TEXT = "Session compacted.";
const CONTINUATION_TEXT = "Session context was compacted. Resume where you left off.";
const REPLY_TEXT = "Resuming the notes edit after compaction.";
const THINK_TEXT = "I need to respond to the latest user message first.";

const textPart = (text) => ({ type: "text", text });
const thinkingPart = (text) => ({ type: "thinking", text });
const callPart = (id, args) => ({ type: "tool_call", id, name: "read_file", detail: args });
const resultPart = (id, detail) => ({ type: "tool_result", id, name: "read_file", detail });

const ARGS1 = '{"path":"notes.md"}';
const ARGS2 = '{"path":"plan.md"}';
const RESULT1 = '{"text":"project notes"}';
const RESULT2 = '{"text":"next steps"}';

const turn = (seq, role, parts) => ({
  seq,
  role,
  text: parts.map((p) => p.text || "").join("\n"),
  parts,
});

const PRIOR_TURNS = [
  turn(10, "user", [textPart("morning check")]),
  turn(11, "model", [textPart("All quiet.")]),
];

const NEW_TURNS = [
  turn(12, "user", [textPart("please add a note about long-running work")]),
  turn(13, "model", [thinkingPart(THINK_TEXT), textPart(FIRST_TEXT), callPart("call_1", ARGS1), callPart("call_2", ARGS2)]),
  turn(14, "user", [resultPart("call_1", RESULT1), resultPart("call_2", RESULT2)]),
  turn(15, "model", [textPart(STOP_TEXT)]),
  turn(16, "user", [textPart(NOTICE_TEXT)]),
  turn(17, "user", [textPart(CONTINUATION_TEXT)]),
  turn(18, "model", [thinkingPart(THINK_TEXT), textPart(REPLY_TEXT)]),
];

// ------------------------------------------------------------------- harness

function createEnv() {
  const doc = makeDocument();
  const store = new Map();
  const localStorage = {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
    removeItem: (k) => store.delete(k),
  };
  const watch = new Channel();
  const turns = new Channel();
  const jobChannels = new Map(); // job_id -> Channel for that job's events
  const envState = { waitingJobs: [], lostJobs: [], deleted: [], posts: [] };
  const stored = { turns: PRIOR_TURNS.slice() };

  const fetch = async (url, opts = {}) => {
    const method = (opts.method || "GET").toUpperCase();
    if (url === "/api/agents") {
      return jsonResponse([{ id: "demo", sessionTurns: stored.turns.length, runtimeValid: true, skills: [] }, { id: "second", sessionTurns: 0, runtimeValid: true, skills: [] }]);
    }
    if (url === "/api/links") return jsonResponse([]);
    if (url === "/api/agents/busy") return jsonResponse({ busy: envState.busy || {} });
    if (url === "/api/push/config") return jsonResponse({ enabled: false, vapidPublicKey: "" });
    if (url.match(/^\/api\/agents\/[^/]+\/history(\?|$)/)) {
      const q = url.includes("after_seq=") ? Number(url.split("after_seq=")[1]) : 0;
      return jsonResponse(stored.turns.filter((t) => t.seq > q));
    }
    if (url.match(/^\/api\/agents\/[^/]+\/watch/)) return { ok: true, status: 200, body: watch.body() };
    if (url.match(/^\/api\/agents\/[^/]+\/turns$/) && method === "POST") {
      if (envState.failNextPost) {
        const status = envState.failNextPost;
        envState.failNextPost = 0;
        return { ok: false, status, json: async () => ({}), text: async () => "" };
      }
      envState.posts.push(opts.body);
      const jobId = "job-" + (envState.jobSeq = (envState.jobSeq || 0) + 1);
      if (!jobChannels.has(jobId)) jobChannels.set(jobId, jobId === "job-1" ? turns : new Channel());
      envState.lastJobId = jobId;
      return { ok: true, status: 202, json: async () => ({ job_id: jobId }) };
    }
    const evMatch = url.match(/^\/api\/agents\/[^/]+\/turns\/([^/]+)\/events$/);
    if (evMatch) {
      const ch = jobChannels.get(evMatch[1]);
      if (!ch) return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
      return { ok: true, status: 200, body: ch.body() };
    }
    if (url.match(/^\/api\/agents\/[^/]+\/turns\/waiting$/)) {
      return jsonResponse({ jobs: (envState.waitingJobs || []).filter((j) => !j.agent_id || j.agent_id === url.split("/")[3]), signalSupported: envState.signalSupported !== false });
    }
    if (url.match(/^\/api\/agents\/[^/]+\/turns\/lost$/)) {
      return jsonResponse({ lost: envState.lostJobs || [] });
    }
    if (url.match(/^\/api\/agents\/[^/]+\/cancel$/) && method === "POST") {
      envState.cancelCalls = (envState.cancelCalls || 0) + 1;
      return { ok: true, status: 200, json: async () => ({}), text: async () => "" };
    }
    if (url.match(/^\/api\/agents\/[^/]+\/turns\//)) {
      if (method === "DELETE" && url.endsWith("/events")) return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
      if (method === "DELETE") {
        envState.deleted.push(url);
        return { ok: true, status: 204, json: async () => ({}), text: async () => "" };
      }
    }
    return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
  };

  const win = {
    matchMedia: () => ({ matches: false, addEventListener() {} }),
    addEventListener() {},
    visualViewport: null,
    isSecureContext: false,
    location: { origin: "http://localhost", href: "http://localhost/", pathname: "/", search: "", hash: "" },
    history: { replaceState() {} },
    navigator: { userAgent: "node", platform: "linux", maxTouchPoints: 0 },
  };
  const timers = [];
  const ctx = vm.createContext({
    console,
    JSON,
    setTimeout,
    clearTimeout,
    setInterval: (fn, ms) => {
      timers.push({ fn, ms });
      return timers.length;
    },
    clearInterval() {},
    TextDecoder,
    TextEncoder,
    AbortController,
    URL,
    URLSearchParams,
    fetch,
    document: doc,
    window: win,
    navigator: win.navigator,
    localStorage,
    location: win.location,
    history: win.history,
    atob: (s) => Buffer.from(s, "base64").toString("binary"),
    btoa: (s) => Buffer.from(s, "binary").toString("base64"),
  });
  vm.runInContext(appSource, ctx, { filename: "app.js" });

  const record = (t) => {
    stored.turns.push(t);
  };
  return { ctx, doc, watch, turns, stored, record, envState, jobChannels };
}

const tick = () => new Promise((res) => setTimeout(res, 0));
const settle = async (n = 8) => {
  for (let i = 0; i < n; i++) await tick();
};

// -------------------------------------------------------------------- tests

test("a page-sent turn that stops for compaction is drawn once", async () => {
  const env = createEnv();
  const { ctx, doc, watch, turns, record } = env;

  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes(STOP_TEXT), false);

  doc.querySelector("#message").value = "please add a note about long-running work";
  const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing indicator shows before live text arrives");

  // watch: the user's own message is stored
  record(NEW_TURNS[0]);
  watch.pushEvent({ type: "turn", seq: 12, turn: NEW_TURNS[0] });
  await settle();

  // local stream: first model text and the two tool calls
  turns.pushEvent({ type: "text", text: FIRST_TEXT });
  turns.pushEvent({ type: "tool_call", callId: "call_1", tool: "read_file", summary: ARGS1 });
  turns.pushEvent({ type: "tool_call", callId: "call_2", tool: "read_file", summary: ARGS2 });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator hides once live text streams");

  // watch: the stored model turn (text + 2 calls) arrives and is drawn
  record(NEW_TURNS[1]);
  watch.pushEvent({ type: "turn", seq: 13, turn: NEW_TURNS[1] });
  await settle();
  assert.equal(
    doc.querySelectorAll("#typing-indicator").length,
    1,
    "typing indicator stays visible while the stored turn's tool calls are still running"
  );

  // watch: the stored results turn pairs in place with the stored tool group
  record(NEW_TURNS[2]);
  watch.pushEvent({ type: "turn", seq: 14, turn: NEW_TURNS[2] });
  await settle();
  assert.equal(
    doc.querySelectorAll("#typing-indicator").length,
    1,
    "typing indicator stays visible while waiting for the next model turn"
  );

  // watch: the stored early-stop turn is drawn
  record(NEW_TURNS[3]);
  watch.pushEvent({ type: "turn", seq: 15, turn: NEW_TURNS[3] });
  await settle();
  assert.equal(
    doc.querySelectorAll("#typing-indicator").length,
    0,
    "typing indicator hides once a stored model turn without tool calls is drawn"
  );

  // local stream: the tool results and the early-stop text still arrive on the live stream
  turns.pushEvent({ type: "tool_update", callId: "call_1", tool: "read_file", status: "completed", summary: "project notes" });
  turns.pushEvent({ type: "tool_update", callId: "call_2", tool: "read_file", status: "completed", summary: "next steps" });
  turns.pushEvent({ type: "text", text: STOP_TEXT });
  await settle();

  // Mid-turn check: the turn is still running (the early stop just happened;
  // no done yet), so anything the live bubble still holds is on screen beside
  // the stored turns.
  const mid = doc.querySelector("#transcript").textContent;
  const midCount = (s) => mid.split(s).length - 1;
  assert.equal(midCount(STOP_TEXT), 1, "early-stop text is drawn once while the turn is still running");
  assert.equal(midCount("Used 2 tools"), 1, "the tool group is drawn once while the turn is still running");
  assert.equal(midCount("Arguments"), 2, "both tool rows keep their arguments once");
  assert.equal(midCount("Result"), 2, "both tool rows pair with their results once");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator stays hidden on superseded local stream events");

  // watch: compaction notice, continuation, and the continuation reply
  record(NEW_TURNS[4]);
  watch.pushEvent({
    type: "compaction",
    seq: 16,
    compaction: { summary: NOTICE_TEXT, turn: NEW_TURNS[4] },
  });
  record(NEW_TURNS[5]);
  watch.pushEvent({ type: "turn", seq: 17, turn: NEW_TURNS[5] });
  await settle();
  assert.equal(
    doc.querySelectorAll("#typing-indicator").length,
    1,
    "typing indicator returns after the continuation user turn while waiting for the reply"
  );

  turns.pushEvent({ type: "text", text: REPLY_TEXT });
  watch.pushEvent({ type: "token_delta", seq: 18, text: REPLY_TEXT });
  await settle();
  assert.equal(
    doc.querySelector("#transcript").textContent.split(REPLY_TEXT).length - 1,
    1,
    "continuation reply streams live once via watch before its stored turn arrives"
  );
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator hides while continuation reply streams live");

  record(NEW_TURNS[6]);
  watch.pushEvent({ type: "turn", seq: 18, turn: NEW_TURNS[6] });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator stays hidden after continuation reply");

  turns.pushEvent({ type: "done" });
  turns.close();
  await sendPromise;
  await settle();

  const text = doc.querySelector("#transcript").textContent;
  const countOf = (s) => text.split(s).length - 1;
  assert.equal(countOf(STOP_TEXT), 1, "the early-stop text must be drawn once");
  assert.equal(countOf(FIRST_TEXT), 1, "the model text must be drawn once");
  assert.equal(countOf(REPLY_TEXT), 1, "the continuation reply must be drawn once");
  assert.equal(countOf("Used 2 tools"), 1, "the tool group must be drawn once");
  assert.equal(countOf(NOTICE_TEXT), 1, "the compaction notice must be drawn once");
  assert.equal(doc.querySelectorAll('[data-optimistic="1"]').length, 0, "the live bubble is gone when the turn ends");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "no typing indicator left behind when the turn ends");

  // ...and the same after a reload: every stored turn shows once.
  await ctx.openAgent("demo");
  await settle();
  const reloaded = doc.querySelector("#transcript").textContent;
  const reloadCount = (s) => reloaded.split(s).length - 1;
  assert.equal(reloadCount(STOP_TEXT), 1, "early-stop text once after a reload");
  assert.equal(reloadCount(FIRST_TEXT), 1, "model text once after a reload");
  assert.equal(reloadCount(REPLY_TEXT), 1, "continuation reply once after a reload");
  assert.equal(reloadCount("Used 2 tools"), 1, "tool group once after a reload");
  assert.equal(reloadCount(NOTICE_TEXT), 1, "compaction notice once after a reload");
  assert.equal(reloadCount("Arguments"), 2, "tool arguments stay paired after a reload");
  assert.equal(reloadCount("Result"), 2, "tool results stay paired after a reload");
});

test("a page-sent turn still streams live before its stored turn arrives", async () => {
  const env = createEnv();
  const { ctx, doc, watch, turns, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();

  doc.querySelector("#message").value = "quick question";
  const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing indicator shows before live text arrives");

  const streaming = "streaming answer";
  turns.pushEvent({ type: "text", text: streaming });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes(streaming), true, "live text shows before the stored turn");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator hides once live text streams");

  const userTurn = turn(12, "user", [textPart("quick question")]);
  const modelTurn = turn(13, "model", [textPart(streaming)]);
  record(userTurn);
  watch.pushEvent({ type: "turn", seq: 12, turn: userTurn });
  await settle();
  record(modelTurn);
  watch.pushEvent({ type: "turn", seq: 13, turn: modelTurn });
  await settle();
  const mid = doc.querySelector("#transcript").textContent;
  assert.equal(mid.split(streaming).length - 1, 1, "stored turn replaces the live bubble, not adds to it");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing indicator stays hidden once the stored turn supersedes the live bubble");

  turns.pushEvent({ type: "done" });
  turns.close();
  await sendPromise;
  await settle();
  const text = doc.querySelector("#transcript").textContent;
  assert.equal(text.split(streaming).length - 1, 1, "one copy after the turn ends");
  assert.equal(doc.querySelectorAll('[data-optimistic="1"]').length, 0, "no live bubble left behind");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "no typing indicator left behind");
});

test("a page-sent turn with two tool rounds keeps live text, running tools, and typing dots between stored turns", async () => {
  const env = createEnv();
  const { ctx, doc, watch, turns, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();

  const round1Text = "Checking the project notes first.";
  const round2Chunk1 = "Now checking ";
  const round2Chunk2 = "the follow-up plan.";
  const round2Text = round2Chunk1 + round2Chunk2;
  const finalText = "Both files look consistent.";
  const args1 = '{"path":"notes.md"}';
  const args2 = '{"path":"plan.md"}';
  const res1 = '{"text":"notes ok"}';
  const res2 = '{"text":"plan ok"}';

  doc.querySelector("#message").value = "check both files";
  const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots show before first-round text");

  const userTurn = turn(12, "user", [textPart("check both files")]);
  record(userTurn);
  watch.pushEvent({ type: "turn", seq: 12, turn: userTurn });
  await settle();

  // Round 1 streams live on the local bubble; watch deltas are skipped while local bubble is active.
  turns.pushEvent({ type: "text", text: round1Text });
  watch.pushEvent({ type: "token_delta", seq: 13, text: round1Text });
  turns.pushEvent({ type: "tool_call", callId: "call_1", tool: "read_file", summary: args1 });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.split(round1Text).length - 1, 1, "round 1 text shown once while local bubble is active");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing dots hide while round 1 text is live");

  // Stored round 1 model turn retires the local bubble; tool call is pending so dots appear.
  const round1Model = turn(13, "model", [textPart(round1Text), callPart("call_1", args1)]);
  record(round1Model);
  watch.pushEvent({ type: "turn", seq: 13, turn: round1Model });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.split(round1Text).length - 1, 1, "round 1 text drawn once after stored turn");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots show after round 1 stored turn while tool runs");

  // Late watch tool_update for already-stored call_1 updates in place without duplicating the tool row.
  watch.pushEvent({ type: "tool_update", seq: 14, callId: "call_1", tool: "read_file", status: "completed", summary: "notes ok" });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.split("Used read_file").length - 1, 1, "watch tool_update for stored call_1 does not duplicate tool row");

  // Stored round 1 tool result arrives; waiting for round 2 so dots remain visible.
  const round1Result = turn(14, "user", [resultPart("call_1", res1)]);
  record(round1Result);
  watch.pushEvent({ type: "turn", seq: 14, turn: round1Result });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots stay visible between stored turns when nothing live is shown yet");

  // Round 2: watch takes over live rendering after supersession.
  // First, live text streams chunk by chunk.
  watch.pushEvent({ type: "token_delta", seq: 15, text: round2Chunk1 });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes(round2Chunk1), true, "round 2 first chunk streams live");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing dots hide once round 2 live text arrives");

  watch.pushEvent({ type: "token_delta", seq: 15, text: round2Chunk2 });
  watch.pushEvent({ type: "tool_call", callId: "call_2", tool: "read_file", summary: args2 });
  await settle();
  const round2Live = doc.querySelector("#transcript").textContent;
  assert.equal(round2Live.split(round2Text).length - 1, 1, "round 2 live text shown once before stored turn");
  assert.equal(round2Live.includes("running"), true, "round 2 running tool status is visible live");
  assert.equal(round2Live.includes(args2), true, "round 2 running tool arguments are visible live");
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 2, "one stored tool row plus one live running tool row");

  // Round 2 stored model turn replaces the live watch bubble without duplicating text or tool row.
  const round2Model = turn(15, "model", [textPart(round2Text), callPart("call_2", args2)]);
  record(round2Model);
  watch.pushEvent({ type: "turn", seq: 15, turn: round2Model });
  await settle();
  const afterRound2Model = doc.querySelector("#transcript").textContent;
  assert.equal(afterRound2Model.split(round2Text).length - 1, 1, "round 2 text drawn once after stored turn");
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 2, "round 2 tool row drawn once after stored turn");
  assert.equal(afterRound2Model.split("Arguments").length - 1, 2, "both tool rows keep their arguments once after stored turn");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "live watch bubble cleared when round 2 stored turn arrives");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots return while round 2 tool runs");

  // Round 2 stored tool result arrives; waiting for final reply so dots stay visible.
  const round2Result = turn(16, "user", [resultPart("call_2", res2)]);
  record(round2Result);
  watch.pushEvent({ type: "turn", seq: 16, turn: round2Result });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots stay visible while waiting for final answer");

  // Final reply streams live via watch, then lands as the final stored model turn.
  watch.pushEvent({ type: "token_delta", seq: 17, text: finalText });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.split(finalText).length - 1, 1, "final reply streams live before stored turn");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing dots hide while final reply streams");

  const finalModel = turn(17, "model", [textPart(finalText)]);
  record(finalModel);
  watch.pushEvent({ type: "turn", seq: 17, turn: finalModel });
  await settle();
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "typing dots hide once final stored model turn lands");

  // Late local stream events after supersession are ignored, then done ends the turn cleanly.
  turns.pushEvent({ type: "text", text: round2Text });
  turns.pushEvent({ type: "tool_call", callId: "call_2", tool: "read_file", summary: args2 });
  turns.pushEvent({ type: "tool_update", callId: "call_2", tool: "read_file", status: "completed", summary: "plan ok" });
  turns.pushEvent({ type: "text", text: finalText });
  turns.pushEvent({ type: "done" });
  turns.close();
  await sendPromise;
  await settle();

  const text = doc.querySelector("#transcript").textContent;
  const countOf = (s) => text.split(s).length - 1;
  assert.equal(countOf(round1Text), 1, "round 1 text drawn once at end of turn");
  assert.equal(countOf(round2Text), 1, "round 2 text drawn once at end of turn");
  assert.equal(countOf(finalText), 1, "final text drawn once at end of turn");
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 2, "both tool rows drawn once at end of turn");
  assert.equal(countOf("Arguments"), 2, "both tool rows keep their arguments once at end of turn");
  assert.equal(countOf("Result"), 2, "both tool rows pair with their results once at end of turn");
  assert.equal(countOf(res1), 1, "round 1 tool result drawn once at end of turn");
  assert.equal(countOf(res2), 1, "round 2 tool result drawn once at end of turn");
  assert.equal(doc.querySelectorAll('[data-optimistic="1"]').length, 0, "no optimistic bubble left behind");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "no live watch bubble left behind");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "no typing indicator left behind");

  // Reload produces the exact same drawn-once transcript.
  await ctx.openAgent("demo");
  await settle();
  const reloaded = doc.querySelector("#transcript").textContent;
  const reloadCount = (s) => reloaded.split(s).length - 1;
  assert.equal(reloadCount(round1Text), 1, "round 1 text once after reload");
  assert.equal(reloadCount(round2Text), 1, "round 2 text once after reload");
  assert.equal(reloadCount(finalText), 1, "final text once after reload");
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 2, "both tool rows once after reload");
  assert.equal(reloadCount("Arguments"), 2, "tool arguments stay paired after reload");
  assert.equal(reloadCount("Result"), 2, "tool results stay paired after reload");
  assert.equal(reloadCount(res1), 1, "round 1 tool result once after reload");
  assert.equal(reloadCount(res2), 1, "round 2 tool result once after reload");
});

test("watch tool_update after a flushed stored tool_call before text updates in place without duplicating", async () => {
  const env = createEnv();
  const { ctx, doc, watch, turns, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();

  const afterCallText = "Queued the file check.";
  const finalText = "Check complete.";
  const args1 = '{"path":"notes.md"}';
  const res1 = '{"text":"notes ok"}';

  doc.querySelector("#message").value = "run flushed tool order";
  const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();

  const userTurn = turn(12, "user", [textPart("run flushed tool order")]);
  record(userTurn);
  watch.pushEvent({ type: "turn", seq: 12, turn: userTurn });
  await settle();

  // Stored model turn has tool_call BEFORE text, so renderTranscriptItems flushes
  // the tool row before rendering the trailing prose.
  const flushedModel = turn(13, "model", [callPart("call_1", args1), textPart(afterCallText)]);
  record(flushedModel);
  watch.pushEvent({ type: "turn", seq: 13, turn: flushedModel });
  await settle();

  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "one durable tool row before watch update");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "no live-watch bubble after stored model turn");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 1, "typing dots show while flushed tool call runs");

  // Watch tool_call and tool_update for the flushed durable call must update in place.
  watch.pushEvent({ type: "tool_call", seq: 14, callId: "call_1", tool: "read_file", summary: args1 });
  await settle();
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "watch tool_call for flushed call does not duplicate row");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "no live-watch bubble created for flushed tool_call");
  assert.equal(doc.querySelector("#transcript").textContent.includes("running"), true, "flushed durable row reflects running status");

  watch.pushEvent({ type: "tool_update", seq: 14, callId: "call_1", tool: "read_file", status: "completed", summary: "notes ok" });
  await settle();
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "watch tool_update for flushed call updates in place without duplicating");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "no live-watch bubble created for flushed tool_update");
  assert.equal(doc.querySelector("#transcript").textContent.includes("completed"), true, "flushed durable row reflects completed status");

  // Stored tool_result pairs in place with the flushed durable call.
  const resultTurn = turn(14, "user", [resultPart("call_1", res1)]);
  record(resultTurn);
  watch.pushEvent({ type: "turn", seq: 14, turn: resultTurn });
  await settle();
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "stored tool_result pairs with flushed tool row");
  assert.equal(doc.querySelector("#transcript").textContent.split("Arguments").length - 1, 1, "arguments appear once");
  assert.equal(doc.querySelector("#transcript").textContent.split("Result").length - 1, 1, "result appears once");
  assert.equal(doc.querySelector("#transcript").textContent.split(res1).length - 1, 1, "full stored result paired in place");

  // Final reply finishes the turn cleanly.
  const finalModel = turn(15, "model", [textPart(finalText)]);
  record(finalModel);
  watch.pushEvent({ type: "turn", seq: 15, turn: finalModel });
  await settle();
  turns.pushEvent({ type: "done" });
  turns.close();
  await sendPromise;
  await settle();

  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "one tool row at end of turn");
  assert.equal(doc.querySelectorAll('[data-live-watch="1"]').length, 0, "no live-watch bubble left behind");
  assert.equal(doc.querySelectorAll("#typing-indicator").length, 0, "no typing indicator left behind");

  // Reload keeps the flushed tool call and result paired once.
  await ctx.openAgent("demo");
  await settle();
  const reloaded = doc.querySelector("#transcript").textContent;
  assert.equal(doc.querySelectorAll(".disclosure-tool").length, 1, "one tool row after reload");
  assert.equal(reloaded.split("Arguments").length - 1, 1, "arguments once after reload");
  assert.equal(reloaded.split("Result").length - 1, 1, "result once after reload");
  assert.equal(reloaded.split(res1).length - 1, 1, "result payload once after reload");
  assert.equal(reloaded.split(afterCallText).length - 1, 1, "trailing text once after reload");
  assert.equal(reloaded.split(finalText).length - 1, 1, "final reply once after reload");
});

test("same-name concurrent tool updates match by exact callId across durable, live-watch, and local streams", async () => {
  // Part A: watch path — durable call_1 and live-watch call_2 are both named read_file.
  // A late update for call_1 must update durable call_1, not hijack live call_2.
  {
    const env = createEnv();
    const { ctx, doc, watch, turns, record } = env;
    await ctx.loadAgents();
    await ctx.openAgent("demo");
    await settle();

    const args1 = '{"path":"notes.md"}';
    const args2 = '{"path":"plan.md"}';

    doc.querySelector("#message").value = "run concurrent reads";
    const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
    await settle();

    const userTurn = turn(12, "user", [textPart("run concurrent reads")]);
    record(userTurn);
    watch.pushEvent({ type: "turn", seq: 12, turn: userTurn });
    await settle();

    const modelTurn = turn(13, "model", [callPart("call_1", args1)]);
    record(modelTurn);
    watch.pushEvent({ type: "turn", seq: 13, turn: modelTurn });
    await settle();

    // Live-watch announces a second same-name tool call (call_2).
    watch.pushEvent({ type: "tool_call", seq: 14, callId: "call_2", tool: "read_file", summary: args2 });
    await settle();
    assert.equal(doc.querySelectorAll(".disclosure-tool").length, 2, "one durable call_1 and one live call_2");

    // Late update for call_1 arrives while call_2 is still running in liveWatchTurn.
    watch.pushEvent({ type: "tool_update", seq: 14, callId: "call_1", tool: "read_file", status: "completed", summary: "old-result" });
    await settle();

    const liveBubble = doc.querySelector('[data-live-watch="1"]');
    assert.ok(liveBubble, "live-watch bubble for call_2 remains mounted");
    assert.equal(liveBubble.textContent.includes("running"), true, "live call_2 stays running when call_1 updates");
    assert.equal(liveBubble.textContent.includes("old-result"), false, "live call_2 must not receive call_1's result");
    assert.equal(liveBubble.textContent.includes("completed"), false, "live call_2 must not be marked completed by call_1's update");

    const allTools = doc.querySelectorAll(".disclosure-tool");
    assert.equal(allTools.length, 2, "no duplicate tool row created");
    const durableRow = allTools.find((el) => el.textContent.includes(args1));
    assert.ok(durableRow, "durable call_1 row exists");
    assert.equal(durableRow.textContent.includes("completed"), true, "durable call_1 is marked completed");
    assert.equal(durableRow.textContent.includes("old-result"), true, "durable call_1 receives its own result");

    // Now call_2 completes with its own result.
    watch.pushEvent({ type: "tool_update", seq: 14, callId: "call_2", tool: "read_file", status: "completed", summary: "new-result" });
    await settle();
    assert.equal(liveBubble.textContent.includes("completed"), true, "live call_2 is marked completed by its own update");
    assert.equal(liveBubble.textContent.includes("new-result"), true, "live call_2 receives its own result");
    assert.equal(durableRow.textContent.includes("new-result"), false, "durable call_1 does not receive call_2's result");

    turns.pushEvent({ type: "done" });
    turns.close();
    await sendPromise;
    await settle();
  }

  // Part B: local-stream path (before supersession) — an update with a non-matching
  // callId must not overwrite a running same-name tool call with a different callId.
  {
    const env = createEnv();
    const { ctx, doc, turns } = env;
    await ctx.loadAgents();
    await ctx.openAgent("demo");
    await settle();

    const args2 = '{"path":"plan.md"}';
    doc.querySelector("#message").value = "local concurrent reads";
    const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
    await settle();

    turns.pushEvent({ type: "tool_call", callId: "call_2", tool: "read_file", summary: args2 });
    turns.pushEvent({ type: "tool_update", callId: "call_1", tool: "read_file", status: "completed", summary: "other-result" });
    await settle();

    const localTools = doc.querySelectorAll(".disclosure-tool");
    assert.equal(localTools.length, 2, "mismatched callId does not hijack call_2 on local stream");
    const call2Row = localTools.find((el) => el.textContent.includes(args2));
    assert.ok(call2Row, "local call_2 row exists");
    assert.equal(call2Row.textContent.includes("running"), true, "local call_2 stays running");
    assert.equal(call2Row.textContent.includes("other-result"), false, "local call_2 does not receive call_1's result");

    turns.pushEvent({ type: "tool_update", callId: "call_2", tool: "read_file", status: "completed", summary: "live-result" });
    await settle();
    const updatedCall2Row = doc.querySelectorAll(".disclosure-tool").find((el) => el.textContent.includes(args2));
    assert.ok(updatedCall2Row, "updated local call_2 row exists");
    assert.equal(updatedCall2Row.textContent.includes("completed"), true, "local call_2 completes on its own callId");
    assert.equal(updatedCall2Row.textContent.includes("live-result"), true, "local call_2 receives its own result");

    turns.pushEvent({ type: "done" });
    turns.close();
    await sendPromise;
    await settle();
  }
});


test("casual timestamp wording handles boundaries, future times, and invalid input", () => {
  const { ctx } = createEnv();
  const now = Date.parse("2026-12-30T16:00:00Z");
  assert.equal(ctx.formatDurationWords(42_000), "42s");
  assert.equal(ctx.casualTimeTooltipText(now - 42_000, now), "42s ago");
  assert.equal(ctx.casualTimeTooltipText(now - 60_000, now), "1m ago");
  assert.equal(ctx.casualTimeTooltipText(now - (5 * 60 + 12) * 1000, now), "5m 12s ago");
  assert.equal(ctx.casualTimeTooltipText(now - 60 * 60 * 1000, now), "1h ago");
  assert.equal(ctx.casualTimeTooltipText(now - (3 * 60 + 5) * 60 * 1000, now), "3h 5m ago");
  assert.equal(ctx.casualTimeTooltipText(now + 1000, now), "just now");
  assert.equal(ctx.casualTimeTooltipText(NaN, now), "");
  const ordinary = ctx.casualTimeTooltipText(now - 10 * 60 * 60 * 1000, now, "UTC", "en-US");
  assert.equal(ordinary, ctx.ordinaryDateTimeText(now - 10 * 60 * 60 * 1000, "UTC", "en-US"));
  assert.equal(ordinary.includes("ago"), false);
});

test("casual timestamps preserve text, reject invalid dates, and honor time zones", () => {
  const { ctx, doc } = createEnv();
  const invalid = "[Current datetime: not-a-date]";
  const p = doc.createElement("p");
  ctx.renderInline(p, invalid);
  assert.equal(p.textContent, invalid);
  assert.equal(p.querySelectorAll(".casual-time").length, 0);

  const ts = Date.UTC(2026, 0, 2, 3, 4, 5);
  const utc = ctx.ordinaryDateTimeText(ts, "UTC", "en-US");
  const tokyo = ctx.ordinaryDateTimeText(ts, "Asia/Tokyo", "en-US");
  assert.notEqual(utc, tokyo);
  assert.match(utc, /2026/);
  assert.match(tokyo, /2026/);

  const now = Date.parse("2026-12-30T16:00:00Z");
  const original = `[Current datetime: ${new Date(now - 42_000).toISOString()}]`;
  const q = doc.createElement("p");
  ctx.renderInline(q, original);
  assert.equal(q.textContent, original);
  assert.equal(q.querySelectorAll(".casual-time").length, 1);

  const human = "[Current datetime: Wed Dec 30 04:29:24 PM MST 2026]";
  const r = doc.createElement("p");
  ctx.renderInline(r, human);
  assert.equal(r.textContent, human);
  assert.equal(r.querySelectorAll(".casual-time").length, 1);

  const invalidCalendar = "2026-02-30T10:00:00Z";
  const bad = doc.createElement("p");
  ctx.renderInline(bad, invalidCalendar);
  assert.equal(bad.textContent, invalidCalendar);
  assert.equal(bad.querySelectorAll(".casual-time").length, 0);
});

test("casual timestamp tap, keyboard, counting, and shared ticker work", async () => {
  const { ctx, doc } = createEnv();
  let now = Date.parse("2026-12-30T16:00:00Z");
  class FakeDate extends Date {
    static now() { return now; }
  }
  ctx.Date = FakeDate;
  const p = doc.createElement("p");
  doc.body.appendChild(p);
  const original = new Date(now - 42_000).toISOString();
  ctx.renderInline(p, original);
  const widget = p.querySelector(".casual-time");
  assert.ok(widget);
  assert.equal(widget.getAttribute("data-tooltip"), "42s ago");
  const timer = ctx.ensureCasualTimeTicker();
  assert.notEqual(timer, null);
  const second = doc.createElement("p");
  doc.body.appendChild(second);
  ctx.renderInline(second, original);
  assert.equal(ctx.ensureCasualTimeTicker(), timer);
  assert.equal(ctx.formatBusyTooltip(new Date(now - 60_000).toISOString()), "Busy for 1m");
  await widget.fire("mouseenter", {});
  assert.equal(widget.getAttribute("data-open"), "true");
  await widget.fire("mouseleave", {});
  assert.equal(widget.getAttribute("data-open"), "false");

  await widget.fire("click", {});
  assert.equal(widget.getAttribute("data-open"), "true");
  now += 1000;
  ctx.updateCasualTimes();
  assert.equal(widget.getAttribute("data-tooltip"), "43s ago");
  await widget.fire("keydown", { key: "Enter", preventDefault() {} });
  assert.equal(widget.getAttribute("data-open"), "false");
  await widget.fire("keydown", { key: " ", preventDefault() {} });
  assert.equal(widget.getAttribute("data-open"), "true");
  await widget.fire("keydown", { key: "Escape", preventDefault() {} });
  assert.equal(widget.getAttribute("data-open"), "false");
  await widget.fire("focus", {});
  assert.equal(widget.getAttribute("data-open"), "true");
  await widget.fire("blur", {});
  assert.equal(widget.getAttribute("data-open"), "false");
});


test("casual timestamps allow selection and keep tooltips in the viewport", async () => {
  const { ctx, doc } = createEnv();
  const code = doc.createElement("pre");
  code.className = "code-block";
  code.style.overflow = "auto";
  doc.body.appendChild(code);
  const original = "2026-12-30T16:00:00Z";
  ctx.renderInline(code, original);
  const widget = code.querySelector(".casual-time");
  assert.equal(widget.tagName, "SPAN");
  assert.equal(widget.getAttribute("role"), "button");
  assert.equal(widget.getAttribute("tabindex"), "0");

  let selecting = true;
  doc.getSelection = () => ({
    isCollapsed: !selecting,
    toString: () => selecting ? "selected text" : "",
  });
  await widget.fire("click", {});
  assert.equal(widget.getAttribute("data-open"), "false");
  selecting = false;
  await widget.fire("click", {});
  assert.equal(widget.getAttribute("data-open"), "true");

  ctx.window.innerWidth = 390;
  ctx.window.innerHeight = 640;
  widget.getBoundingClientRect = () => ({ left: 370, right: 389, top: 0, bottom: 20, width: 19, height: 20 });
  const tip = ctx.ensureCasualTooltip();
  tip.getBoundingClientRect = () => ({ width: 374, height: 32 });
  ctx.setCasualOpen(widget, true);
  assert.equal(tip.parentNode, doc.body);
  assert.equal(tip.hidden, false);
  assert.equal(tip.style.left, "8px");
  assert.ok(parseFloat(tip.style.top) >= 8);
  assert.notEqual(tip.parentNode, code);

  tip.getBoundingClientRect = () => ({ width: 100, height: 32 });
  widget.getBoundingClientRect = () => ({ left: 20, right: 40, top: 100, bottom: 120, width: 20, height: 20 });
  ctx.positionCasualTooltip(widget, tip);
  assert.equal(tip.style.left, "20px");
  assert.equal(tip.style.top, "124px");

  const css = fs.readFileSync(path.join(here, "static", "style.css"), "utf8");
  assert.match(css, /\.casual-time\s*\{[^}]*display:\s*inline;/s);
  assert.match(css, /\.casual-time-tooltip\s*\{[^}]*position:\s*fixed;/s);
});


test("outside tap closes a pinned casual tooltip at 390px", async () => {
  const { ctx, doc } = createEnv();
  ctx.window.innerWidth = 390;
  ctx.window.innerHeight = 640;
  const p = doc.createElement("p");
  doc.body.appendChild(p);
  ctx.renderInline(p, "2026-12-30T16:00:00Z");
  const widget = p.querySelector(".casual-time");
  await widget.fire("click", {});
  assert.equal(widget.getAttribute("data-open"), "true");
  const tip = doc.querySelector("#casual-time-tooltip");
  assert.equal(tip.hidden, false);

  const outside = doc.createElement("div");
  doc.body.appendChild(outside);
  await doc.body.fire("click", { target: outside });
  assert.equal(widget.getAttribute("data-open"), "false");
  assert.equal(widget.getAttribute("data-pinned"), "false");
  assert.equal(tip.hidden, true);

  await widget.fire("click", {});
  assert.equal(widget.getAttribute("data-open"), "true");
});

test("withdrawn event is terminal and does not print stream-ended", async () => {
  const env = createEnv();
  const { ctx, doc, turns } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  doc.querySelector("#message").value = "wait for me";
  const sendPromise = doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();
  turns.pushEvent({ type: "waiting", ahead: 1 });
  await settle();
  turns.pushEvent({ type: "withdrawn" });
  turns.close();
  await sendPromise;
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes("Stream ended unexpectedly"), false);
  assert.equal(doc.querySelector("#transcript").textContent.includes("Queued message withdrawn."), true);
});

test("reload while waiting restores the queued message with a withdraw button", async () => {
  const env = createEnv();
  const { ctx, doc, envState } = env;
  envState.waitingJobs = [{ job_id: "job-9", message: "still waiting", state: "waiting", ahead: 1, enqueued_at: "2026-12-31T00:00:00Z" }];
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  const text = doc.querySelector("#waiting-block").textContent;
  assert.equal(text.includes("still waiting"), true);
  assert.equal(text.includes("Queued — 1 ahead"), true);
  const btn = doc.querySelector(".withdraw-button");
  assert.ok(btn, "withdraw button present for a waiting restored job");
  btn.fire("click");
  await settle();
  assert.equal(envState.deleted.length, 1);
  assert.equal(envState.deleted[0], "/api/agents/demo/turns/job-9");
});

test("lost message dismisses and resend posts then dismisses", async () => {
  const env = createEnv();
  const { ctx, doc, envState } = env;
  envState.lostJobs = [{ job_id: "lost-1", agent_id: "demo", message: "was waiting", enqueued_at: "2026-12-31T00:00:00Z" }];
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes("Lost in a restart: was waiting"), true);
  const buttons = [...doc.querySelectorAll("button")].filter((b) => b.textContent === "Resend");
  assert.equal(buttons.length, 1);
  buttons[0].fire("click");
  await settle();
  assert.equal(envState.posts.length, 1);
  assert.equal(JSON.parse(envState.posts[0]).message, "was waiting");
  assert.equal(envState.deleted.includes("/api/agents/demo/turns/lost/lost-1"), true);
});

test("opening the agent while a job runs gives exactly one bubble", async () => {
  const env = createEnv();
  const { ctx, doc, envState, stored } = env;
  // The running job's message is already in session history.
  stored.turns.push({ seq: 19, role: "user", text: "already running", parts: [{ type: "text", text: "already running" }] });
  envState.waitingJobs = [{ job_id: "job-run", message: "already running", state: "running", ahead: 0, enqueued_at: "2026-12-31T00:00:00Z" }];
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  const countBubbles = () => [...doc.querySelectorAll("#transcript li")].filter((el) => el.textContent.includes("already running")).length;
  assert.equal(countBubbles(), 1, "running job must not duplicate its history bubble");
  await settle();
  assert.equal(countBubbles(), 1, "still exactly one bubble after it ends");
});

async function sendFromComposer(doc, text) {
  doc.querySelector("#message").value = text;
  doc.querySelector("#send-form").fire("submit", { preventDefault() {} });
  await settle();
}

test("three messages in a row while busy each show Queued with Withdraw", async () => {
  const env = createEnv();
  const { ctx, doc, jobChannels } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "one");
  await sendFromComposer(doc, "two");
  await sendFromComposer(doc, "three");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-2").pushEvent({ type: "waiting", ahead: 1 });
  jobChannels.get("job-3").pushEvent({ type: "waiting", ahead: 2 });
  await settle();
  const notes = [...doc.querySelectorAll("#waiting-block .queued-note")];
  assert.equal(notes.length, 3, "all three rows stay in the waiting block");
  assert.equal(notes[0].textContent.includes("Running…"), true, "started job shows Running");
  assert.equal(notes[1].textContent.includes("Queued — 1 ahead"), true);
  assert.equal(notes[2].textContent.includes("Queued — 2 ahead"), true);
  assert.equal(doc.querySelectorAll("#waiting-block .withdraw-button").length, 2, "only waiting jobs offer Withdraw");
  // The text box stays usable while the agent is busy.
  assert.equal(doc.querySelector("#message").disabled, false);
  assert.equal(doc.querySelector("#send-button").hidden, false);
  assert.equal(doc.querySelector("#cancel-button").hidden, false);
});

test("withdrawing the middle message leaves the others in line", async () => {
  const env = createEnv();
  const { ctx, doc, jobChannels, envState } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "one");
  await sendFromComposer(doc, "two");
  await sendFromComposer(doc, "three");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-2").pushEvent({ type: "waiting", ahead: 1 });
  jobChannels.get("job-3").pushEvent({ type: "waiting", ahead: 2 });
  await settle();
  const buttons = [...doc.querySelectorAll(".queued-note .withdraw-button")];
  assert.equal(buttons.length, 2);
  buttons[0].fire("click"); // withdraw "two"
  await settle();
  assert.equal(envState.deleted.length, 1);
  assert.equal(envState.deleted[0], "/api/agents/demo/turns/job-2");
  jobChannels.get("job-2").pushEvent({ type: "withdrawn" });
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes("Queued message withdrawn."), true);
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 2, "one and three still in the block");
});

test("Stop during the first turn leaves two waiting messages in line", async () => {
  const env = createEnv();
  const { ctx, doc, jobChannels, envState } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "one");
  await sendFromComposer(doc, "two");
  await sendFromComposer(doc, "three");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-2").pushEvent({ type: "waiting", ahead: 1 });
  jobChannels.get("job-3").pushEvent({ type: "waiting", ahead: 2 });
  await settle();
  doc.querySelector("#cancel-button").fire("click");
  await settle();
  assert.equal(envState.cancelCalls, 1, "Stop calls CancelTurn once");
  jobChannels.get("job-1").pushEvent({ type: "cancelled" });
  await settle();
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 3, "all messages stay in the block after Stop");
});

test("reload with two waiting restores both bubbles and notes", async () => {
  const env = createEnv();
  const { ctx, doc, envState } = env;
  envState.waitingJobs = [
    { job_id: "job-a", message: "first waiting", state: "waiting", ahead: 0, enqueued_at: "2026-12-31T00:00:00Z" },
    { job_id: "job-b", message: "second waiting", state: "waiting", ahead: 1, enqueued_at: "2026-12-31T00:00:01Z" },
  ];
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  const text = doc.querySelector("#waiting-block").textContent;
  assert.equal(text.includes("first waiting"), true);
  assert.equal(text.includes("second waiting"), true);
  assert.equal(text.includes("Queued — agent busy"), true);
  assert.equal(text.includes("Queued — 1 ahead"), true);
});

test("phone-size state: Send, Stop and the text box are all usable while busy", async () => {
  const env = createEnv();
  const { ctx, doc, jobChannels } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "busy one");
  await sendFromComposer(doc, "waiting one");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-2").pushEvent({ type: "waiting", ahead: 1 });
  await settle();
  assert.equal(doc.querySelector("#message").disabled, false, "text box enabled while busy");
  assert.equal(doc.querySelector("#send-button").hidden, false, "Send visible while busy");
  assert.equal(doc.querySelector("#send-button").disabled, false, "Send enabled while busy");
  assert.equal(doc.querySelector("#cancel-button").hidden, false, "Stop visible next to Send");
  assert.equal(doc.querySelector("#cancel-button").disabled, false, "Stop enabled");
});

// Colin's case: three sent, then the watch event for "one", then its
// answer, then "two" - all three bubbles must stay, each with the
// right note.
test("stored turns arriving while messages wait keep all three bubbles", async () => {
  const env = createEnv();
  const { ctx, doc, watch, turns, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "one");
  await sendFromComposer(doc, "two");
  await sendFromComposer(doc, "three");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-2").pushEvent({ type: "waiting", ahead: 1 });
  jobChannels.get("job-3").pushEvent({ type: "waiting", ahead: 2 });
  await settle();
  // "one" is stored by the watch stream; its answer follows.
  record(turn(12, "user", [textPart("one")]));
  watch.pushEvent({ type: "turn", seq: 12, turn: turn(12, "user", [textPart("one")]) });
  await settle();
  record(turn(13, "model", [textPart("answer one")]));
  watch.pushEvent({ type: "turn", seq: 13, turn: turn(13, "model", [textPart("answer one")]) });
  await settle();
  record(turn(14, "user", [textPart("two")]));
  watch.pushEvent({ type: "turn", seq: 14, turn: turn(14, "user", [textPart("two")]) });
  await settle();
  const transcriptText = doc.querySelector("#transcript").textContent;
  const waitingText = doc.querySelector("#waiting-block").textContent;
  assert.equal(transcriptText.includes("one"), true, "one stays in transcript");
  assert.equal(transcriptText.includes("answer one"), true, "one's answer stays");
  assert.equal(transcriptText.includes("two"), true, "two stays in transcript");
  assert.equal(waitingText.includes("three"), true, "three still waits");
  assert.equal(waitingText.includes("Queued — 2 ahead"), true, "three keeps its note");
  const transcriptUsers = [...doc.querySelectorAll("#transcript .turn-user")].map((e) => e.textContent.trim());
  assert.equal(transcriptUsers.filter((t) => t === "one" || t === "two").length, 2, "one and two each appear once in the transcript");
  assert.equal([...doc.querySelectorAll("#waiting-block .turn-user")].length, 1, "one waiting bubble");
});

test("Stop is hidden after the last turn finishes", async () => {
  const env = createEnv();
  const { ctx, doc, jobChannels, envState } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "only one");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-1").pushEvent({ type: "text", text: "done" });
  jobChannels.get("job-1").pushEvent({ type: "done" });
  jobChannels.get("job-1").close();
  await settle();
  assert.equal(doc.querySelector("#cancel-button").hidden, true, "Stop hides when no turn runs");
  assert.equal(doc.querySelector("#message").disabled, false, "box stays usable");
});

test("Stop shows during a foreign turn started elsewhere", async () => {
  const env = createEnv();
  const { ctx, doc, watch, envState } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  assert.equal(doc.querySelector("#cancel-button").hidden, true, "Stop hidden while idle");
  // A turn started elsewhere (CLI/Discord): the watch stream reports
  // the stored user turn and the busy poll marks the agent busy.
  envState.busy = { demo: { since: "2026-12-31T00:00:00Z" } };
  watch.pushEvent({ type: "turn", seq: 20, turn: turn(20, "user", [textPart("from the CLI")]) });
  await ctx.pollBusy();
  await settle();
  assert.equal(doc.querySelector("#transcript").textContent.includes("from the CLI"), true);
  assert.equal(doc.querySelector("#cancel-button").hidden, false, "Stop shows during a foreign turn");
  assert.equal(doc.querySelector("#message").disabled, false, "box stays usable during a foreign turn");
  // When the foreign turn ends, the next poll hides Stop again.
  envState.busy = {};
  await ctx.pollBusy();
  await settle();
  assert.equal(doc.querySelector("#cancel-button").hidden, true, "Stop hides after the foreign turn ends");
});

function countUserBubbles(doc, text) {
  return [...doc.querySelectorAll("#transcript .turn-user")].filter((e) => e.textContent.trim() === text).length;
}

test("stored turn before started draws exactly one bubble", async () => {
  const env = createEnv();
  const { ctx, doc, watch, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "hello");
  record(turn(12, "user", [textPart("hello")]));
  watch.pushEvent({ type: "turn", seq: 12, turn: turn(12, "user", [textPart("hello")]) });
  await settle();
  assert.equal(countUserBubbles(doc, "hello"), 1, "stored turn draws one bubble");
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0, "stored turn drops the waiting row");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  jobChannels.get("job-1").pushEvent({ type: "text", text: "hi" });
  jobChannels.get("job-1").pushEvent({ type: "done" });
  jobChannels.get("job-1").close();
  await settle();
  assert.equal(countUserBubbles(doc, "hello"), 1, "started after stored turn adds no second bubble");
});

test("started before stored turn draws exactly one bubble", async () => {
  const env = createEnv();
  const { ctx, doc, watch, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "hello");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  await settle();
  assert.equal(countUserBubbles(doc, "hello"), 0, "started alone draws no user bubble");
  assert.equal([...doc.querySelectorAll("#waiting-block .queued-note")][0].textContent.includes("Running…"), true, "started only changes the label");
  record(turn(12, "user", [textPart("hello")]));
  watch.pushEvent({ type: "turn", seq: 12, turn: turn(12, "user", [textPart("hello")]) });
  await settle();
  assert.equal(countUserBubbles(doc, "hello"), 1, "stored turn draws exactly one bubble");
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0);
});

test("the same text three times drops only the oldest waiting job", async () => {
  const env = createEnv();
  const { ctx, doc, watch, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "ok");
  await sendFromComposer(doc, "ok");
  await sendFromComposer(doc, "ok");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  await settle();
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 3, "started keeps all three rows");
  record(turn(12, "user", [textPart("ok")]));
  watch.pushEvent({ type: "turn", seq: 12, turn: turn(12, "user", [textPart("ok")]) });
  await settle();
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 2, "only the oldest ok leaves the block");
  assert.equal(countUserBubbles(doc, "ok"), 1);
});

test("switch away and back, run to the end, leaves no leftovers", async () => {
  const env = createEnv();
  const { ctx, doc, watch, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "one");
  await sendFromComposer(doc, "two");
  await sendFromComposer(doc, "three");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  await settle();
  await ctx.openAgent("second");
  await settle();
  await ctx.openAgent("demo");
  await settle();
  // The jobs are still running server-side; run each to the end.
  for (const [i, [job, msg]] of [["job-1", "one"], ["job-2", "two"], ["job-3", "three"]].entries()) {
    record(turn(12 + i, "user", [textPart(msg)]));
    watch.pushEvent({ type: "turn", seq: 12 + i, turn: turn(12 + i, "user", [textPart(msg)]) });
    jobChannels.get(job).pushEvent({ type: "started" });
    jobChannels.get(job).pushEvent({ type: "text", text: "reply " + msg });
    jobChannels.get(job).pushEvent({ type: "done" });
    jobChannels.get(job).close();
    await settle();
  }
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0, "waiting block empty at the end");
  assert.equal(doc.querySelectorAll('#transcript li.turn-model[data-optimistic="1"]').length, 0, "no optimistic model bubbles left");
  for (const msg of ["one", "two", "three"]) {
    assert.equal(countUserBubbles(doc, msg), 1, msg + " appears exactly once");
  }
});

test("POST 502 drops the pending row and puts the text back", async () => {
  const env = createEnv();
  const { ctx, doc, envState } = env;
  envState.failNextPost = 502;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "do not lose me");
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0, "failed send leaves no pending row");
  assert.equal(doc.querySelector("#message").value, "do not lose me", "text restored to the box");
});

test("stored turn first, then started: no empty Running row resurrects", async () => {
  const env = createEnv();
  const { ctx, doc, watch, jobChannels, record } = env;
  await ctx.loadAgents();
  await ctx.openAgent("demo");
  await settle();
  await sendFromComposer(doc, "hello");
  record(turn(12, "user", [textPart("hello")]));
  watch.pushEvent({ type: "turn", seq: 12, turn: turn(12, "user", [textPart("hello")]) });
  await settle();
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0, "stored turn drops the row");
  jobChannels.get("job-1").pushEvent({ type: "started" });
  await settle();
  assert.equal(doc.querySelectorAll("#waiting-block > li").length, 0, "started must not recreate the row");
  assert.equal(doc.querySelector("#waiting-block").hidden, true, "waiting block stays hidden");
  assert.equal(countUserBubbles(doc, "hello"), 1);
});
