"use strict";

// Run with `make jsdom` then `node scripts/test_vscode_chats.js` (test-web).
// Drive the real webview, provider, host and sidecar without starting GoGen.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { createRequire } = require("node:module");
const { JSDOM } = require("../tmp/gogen-jsdom/node_modules/jsdom");

class Socket {
  static OPEN = 1;
  constructor() {
    this.readyState = Socket.OPEN;
    this.listeners = {};
    this.sent = [];
  }
  addEventListener(name, fn) { this.listeners[name] = fn; }
  send(json) { this.sent.push(JSON.parse(json)); }
  receive(type, sessionId, fields) {
    this.listeners.message({ data: JSON.stringify({ type, sessionId, ...fields }) });
  }
}

const vscode = {
  workspace: { isTrusted: true },
  commands: { executeCommand: async (name) => assert.equal(name, "gogen.chat.focus") },
};
function load(name) {
  const file = path.join(__dirname, "../editors/vscode", name + ".js");
  const local = createRequire(file);
  const module = { exports: {} };
  function requireStub(id) {
    if (id === "vscode") return vscode;
    if (id === "./editorBridge") return { EditorBridge: class {} };
    if (id === "./binary") return {};
    return local(id);
  }
  vm.runInNewContext(fs.readFileSync(file, "utf8"), {
    module, require: requireStub, WebSocket: Socket, setTimeout, clearTimeout,
  });
  return module.exports;
}

async function main() {
  const { Sidecar } = load("sidecar");
  const { GogenHost } = load("host");
  const { ChatViewProvider } = load("chatView");
  const host = new GogenHost({}, null);
  const sidecar = host.sidecar = new Sidecar("mock", "mock", {});
  sidecar.onEvent((event) => host.onSidecar(event));
  const connected = sidecar.connect();
  const ws = sidecar.ws;
  ws.listeners.open();
  await connected;
  const provider = new ChatViewProvider(host);
  let window;
  const view = {
    webview: {
      cspSource: "mock",
      onDidReceiveMessage(fn) { this.receive = fn; },
      postMessage(data) { window.dispatchEvent(new window.MessageEvent("message", { data })); },
    },
    onDidChangeVisibility() {}, onDidDispose() {},
  };
  provider.resolveWebviewView(view);
  const dom = new JSDOM(view.webview.html, { runScripts: "outside-only", pretendToBeVisual: true });
  window = dom.window;
  const el = (id) => window.document.getElementById(id);
  const tick = () => new Promise((resolve) => setImmediate(resolve));
  const errors = [];
  window.addEventListener("error", (event) => errors.push(event.message));
  window.acquireVsCodeApi = () => ({ getState() {}, postMessage: (m) => view.webview.receive(m) });
  window.CSS ||= {};
  window.CSS.escape ||= (s) => s;
  const config = { model: "test", mcp: "on", providers: [{ name: "default", baseUrl: "mock" }, { name: "lab", baseUrl: "mock" }] };
  const models = [
    { id: "test", current: true, contextLimit: 1000, inputPricePer1M: 1 },
    { id: "test", provider: "lab", contextLimit: 2000, inputPricePer1M: 4 },
  ];
  const detached = () => ws.sent.filter((m) => m.type === "session_detach").map((m) => m.sessionId);
  const submit = async (text) => {
    el("input").value = text;
    el("form").requestSubmit();
    await tick();
  };
  try {
    ws.receive("session_state", "A", { turnActive: true });
    window.eval(window.document.querySelector("script").textContent);
    await tick();
    assert.equal(ws.sent.at(-1).type, "session_attach");
    ws.receive("session_state", "A", { turnActive: true, queue: [{ id: "queued", text: "later" }] });
    ws.receive("history", "A", { history: [{ role: "user", content: "First chat" }] });
    ws.receive("config", "A", config);
    assert.equal(ws.sent.at(-1).type, "list_models");
    // A newer config wins over both a slow list_models and old untagged servers.
    ws.receive("config", "A", { ...config, modelProvider: "lab" });
    ws.receive("models", "A", { model: "test", modelProvider: "default", models });
    ws.receive("models", "", { model: "obsolete", models });
    ws.receive("context", "A", { usedTokens: 500, totalPromptTokens: 1000000 });
    assert.equal(host.currentModelLabel(), "lab · test");
    assert.equal(el("model-label").textContent, "lab · test");
    assert.equal(el("ctx-label").textContent, "~25%");
    assert.equal(el("ctx-provisional").hidden, true, "catalog alone is not a server budget");
    assert.match(el("ctx").title, /Est\. cost: \$4\.00/);
    ws.receive("context", "A", { provisionalLimit: 4096, contextSource: "fallback",
      contextHint: "Set the serving window in Custom or Manual." });
    assert.equal(el("ctx-provisional").hidden, false);
    assert.match(el("ctx").title, /Custom or Manual/);
    ws.receive("context", "A", { contextLimit: 8192, contextSource: "runtime" });
    assert.equal(el("ctx-provisional").hidden, true);
    assert.doesNotMatch(el("ctx").title, /provisional|Custom or Manual/);
    ws.receive("config", "A", { ...config, modelProvider: "missing" });
    ws.receive("context", "A", { usedTokens: 500, totalPromptTokens: 1000000 });
    assert.equal(el("ctx-label").textContent, "—");
    assert.doesNotMatch(el("ctx").title, /Est\. cost/);
    ws.receive("config", "A", { ...config, modelProvider: "lab" });
    const pressure = { usedTokens: 90, contextLimit: 100, warnNearCompact: true, nearCompact: true };
    ws.receive("context", "A", pressure);
    assert.equal(el("chat-title").textContent, "First chat");
    assert.equal(el("ctx-label").textContent, "90%");
    assert.match(el("ctx").title, /nearly full/);
    assert.equal(el("condensed").hidden, true);
    assert.equal(el("log").querySelectorAll(".notice").length, 0);
    const note = { content: "A message was condensed to continue. The original was archived." };
    ws.receive("condensed", "A", note);
    assert.equal(el("condensed").hidden, false);
    assert.equal(el("condensed").querySelector("span").textContent, note.content);
    el("dismiss").click();
    ws.receive("context", "A", pressure);
    ws.receive("condensed", "A", note);
    assert.equal(el("condensed").hidden, true);
    ws.receive("condensed", "A", { content: "Another message was condensed." });
    assert.equal(el("condensed").hidden, false);
    el("input").value = "unfinished draft";
    el("new-chat").click();
    el("new-chat").click();
    await tick();
    assert.equal(ws.sent.filter((m) => m.type === "session_new").length, 1);
    assert.equal(ws.sent.at(-1).sessionId, "A");
    assert.equal(el("send").disabled, true);
    assert.equal(el("input").value, "unfinished draft");
    assert.throws(() => host.sendChat("wrong", "", "A"), /Chat changed/);
    ws.receive("sessions", "", { sessions: [{ id: "older", messageCount: 1 }] });
    assert.equal(ws.sent.at(-1).type, "session_new", "startup list must not override New Chat");
    ws.receive("response", "B", { sessionAction: "clear_chat", content: "New session B." });
    assert.equal(sidecar.sessionId, "A");
    assert.deepEqual(detached(), []);
    ws.receive("clear_chat", "B");
    assert.deepEqual(detached(), ["A"]);
    ws.receive("history", "B");
    assert.equal(ws.sent.at(-1).type, "list_sessions");
    assert.equal(el("send").disabled, true, "don't send under the previous chat's model");
    ws.receive("sessions", "", { sessions: [{ id: "A", label: "First chat", turnActive: true }] });
    assert.match(el("recent").textContent, /First chat/);
    ws.receive("config", "B", config);
    ws.receive("models", "A", { model: "obsolete", models: [] });
    assert.equal(el("model-label").textContent, "test");
    assert.equal(el("ctx-label").textContent, "—/~1k");
    ws.receive("context", "A", { warnNearCompact: true });
    ws.receive("condensed", "A", note);
    ws.receive("stream", "A", { content: "old response" });
    assert.equal(el("chat-title").textContent, "New Chat");
    assert.equal(el("log").childElementCount, 0);
    assert.equal(el("queue").childElementCount, 0);
    assert.equal(el("cancel").hidden, true);
    assert.equal(el("condensed").hidden, true);
    assert.equal(el("input").value, "");
    assert.equal(window.document.activeElement, el("input"));
    assert.equal(sidecar.sessionId, "B");
    assert.throws(() => host.sendChat("stale", "", "A"), /Chat changed/);
    el("input").value = "second";
    el("form").requestSubmit();
    await tick();
    assert.equal(ws.sent.at(-1).sessionId, "B");
    assert.equal(ws.sent.at(-1).content, "second");

    el("input").value = "/sessions";
    el("form").requestSubmit();
    await tick();
    assert.equal(ws.sent.at(-1).type, "list_sessions");
    ws.receive("sessions", "", { sessions: [
      { id: "B", label: "second" }, { id: "A", label: "First chat", turnActive: true },
      { id: "child", label: "Nested", parentId: "A" }, { id: "once", oneshot: true },
    ] });
    assert.equal(el("history").hidden, false);
    assert.equal(el("history-list").children.length, 2);
    el("history-search").value = "FIRST";
    el("history-search").dispatchEvent(new window.Event("input"));
    assert.equal(el("history-list").children.length, 1);
    el("history-list").firstChild.click();
    await tick();
    assert.equal(ws.sent.at(-1).type, "session_resume");
    assert.equal(ws.sent.at(-1).sessionId, "A");
    assert.deepEqual(detached(), ["A"]);
    ws.receive("session_state", "A", { turnActive: true });
    assert.deepEqual(detached(), ["A", "B"]);
    ws.receive("history", "A", {
      history: [{ role: "user", content: "First chat" }],
      rewind: { content: "Hello", contentPos: 5 },
    });
    ws.receive("config", "A", config);
    ws.receive("stream", "A", { content: "Hello", contentPos: 5 });
    ws.receive("stream", "A", { content: "lo world", contentPos: 11 });
    await new Promise((resolve) => window.requestAnimationFrame(resolve));
    assert.equal(el("log").querySelector(".assistant").textContent, "Hello world");
    assert.equal(el("input").value, "unfinished draft");
    assert.equal(el("cancel").hidden, false);
    el("history-btn").click();
    await tick();
    assert.equal(el("history").hidden, false);
    el("history-search").dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    assert.equal(el("history").hidden, true);
    assert.equal(ws.sent.at(-1).type, "list_sessions", "Escape must not cancel the running turn");
    await provider.showAction("newChat");
    ws.receive("response", "A", { content: "Error: cannot switch" });
    assert.equal(el("input").value, "unfinished draft");
    assert.equal(el("send").disabled, false);
    assert.equal(el("chat-title").textContent, "First chat");

    // An explicit current-id request gets a response + config, no history.
    const count = ws.sent.length;
    await submit("/resume A");
    assert.equal(ws.sent.length, count, "current chat is a local no-op");
    host.switchChat({ type: "session_resume", sessionId: "A" });
    ws.receive("response", "A", { content: "Already on session A." });
    ws.receive("config", "A", config);
    assert.equal(el("send").disabled, false);
    assert.equal(el("log").querySelector(".assistant").textContent, "Hello world");
    await submit("/resume missing");
    assert.deepEqual(ws.sent.at(-1), { type: "session_resume", sessionId: "missing" });
    ws.receive("response", "A", { content: "Error: session missing is closing" });
    assert.equal(el("send").disabled, false);
    assert.deepEqual(detached(), ["A", "B"]);

    // A background attachment gets focus_pane instead of session_state.
    // The follow-up attach may itself fail, leaving A live and usable.
    const focus = { sessionAction: "focus_pane", content: "Session B is already open in another pane." };
    for (const failure of ["session_removed", "session_detached"]) {
      host.openSession("B");
      ws.receive("response", "B", focus);
      assert.deepEqual(ws.sent.at(-1), { type: "session_attach", sessionId: "B" });
      ws.receive(failure, "B");
      assert.equal(sidecar.sessionId, "A");
      assert.equal(el("send").disabled, false);
      assert.equal(el("cancel").hidden, false);
      assert.deepEqual(detached(), ["A", "B"]);
    }
    const pendingModels = host.requestModels();
    await submit("/resume latest");
    assert.deepEqual(ws.sent.at(-1), { type: "session_resume", sessionId: "latest" });
    ws.receive("session_detached", "unrelated");
    ws.receive("response", "B", focus);
    assert.deepEqual(ws.sent.at(-1), { type: "session_attach", sessionId: "B" });
    ws.receive("config", "A", config);
    assert.equal(sidecar.sessionId, "A");
    assert.equal(el("send").disabled, true);
    assert.deepEqual(detached(), ["A", "B"]);
    ws.receive("session_state", "B");
    assert.deepEqual(detached(), ["A", "B", "A"]);
    ws.receive("models", "A", { model: "old", models: [] });
    // Empty attach skips history and finishes with config.
    ws.receive("config", "B", config);
    assert.deepEqual(ws.sent.at(-1), { type: "list_models", sessionId: "B" });
    ws.receive("models", "B", { model: "old", models });
    await pendingModels;
    assert.equal(el("send").disabled, false);
    assert.equal(el("model-label").textContent, "test");
    ws.receive("session_state", "B", { turnActive: true });
    await submit("/fork");
    assert.deepEqual(ws.sent.at(-1), { type: "session_fork", sessionId: "B", messageIndex: -1 });
    ws.receive("response", "C", { sessionAction: "clear_chat", content: "Forked new session C." });
    assert.deepEqual(detached(), ["A", "B", "A"]);
    ws.receive("clear_chat", "C");
    ws.receive("history", "C", { history: [{ role: "assistant", content: "forked reply" }] });
    ws.receive("config", "C", { ...config, ...pressure, model: "" });
    ws.receive("models", "C", { model: "test", models });
    assert.equal(el("send").disabled, true, "a stale catalog cannot restore a cleared selection");
    assert.equal(el("model-label").textContent, "Choose a model");
    assert.equal(el("ctx-label").textContent, "90%");
    assert.equal(el("condensed").hidden, true);
    assert.deepEqual(detached(), ["A", "B", "A", "B"]);
    assert.equal(ws.sent.some((m) => m.type === "cancel" || m.type === "session_close"), false);
    assert.deepEqual(errors, []);
    console.log("VS Code chat transitions, model routing, context, drafts and stream replay passed");
  } finally {
    host.finishSwitch();
    window.close();
  }
}

main().catch((err) => { console.error(err); process.exitCode = 1; });
