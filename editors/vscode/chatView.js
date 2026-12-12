const vscode = require("vscode");
const { webviewNonce } = require("./webviewNonce");

class ChatViewProvider {
  constructor(host) {
    this.host = host;
    this.view = null;
    this.unsubscribe = null;
  }

  resolveWebviewView(view) {
    this.view = view;
    view.webview.options = { enableScripts: true };
    view.webview.onDidReceiveMessage((msg) => this.onWebview(msg));
    view.webview.html = chatHtml(view.webview);
    view.onDidChangeVisibility(() => {
      if (view.visible && !this.host.sidecar) {
        this.host.ensureStarted().catch(() => {});
      }
    });
    view.onDidDispose(() => {
      if (this.unsubscribe) {
        this.unsubscribe();
        this.unsubscribe = null;
      }
      this.view = null;
    });
  }

  async showAction(action) {
    this.host.resumeDone = true;
    await vscode.commands.executeCommand("gogen.chat.focus");
    if (!this.unsubscribe) {
      this.pendingAction = action;
      return;
    }
    return this.onWebview({ type: action });
  }

  onWebview(msg) {
    if (!msg) {
      return;
    }
    if (msg.type === "ready") {
      if (this.unsubscribe) this.unsubscribe();
      this.unsubscribe = this.host.subscribe((event) => this.post(event));
      this.host.replayPathApproval();
      const action = this.pendingAction;
      this.pendingAction = null;
      // The board may already have started the sidecar before chat opened.
      return this.host.attachChat().then(() => {
        if (action) return this.onWebview({ type: action });
      }).catch((err) => this.post({ type: "notice", text: err.message }));
    }
    if (msg.type === "newChat" || msg.type === "chatHistory" || msg.type === "openChat" || msg.type === "forkChat") {
      this.host.resumeDone = true;
      return this.host.ensureStarted().then(() => {
        if (msg.type === "newChat") return this.host.newChat();
        if (msg.type === "openChat") return this.host.openSession(msg.id);
        if (msg.type === "forkChat") return this.host.switchChat({ type: "session_fork", messageIndex: msg.id });
        this.post({ type: "showHistory" });
        this.host.listChats();
      }).catch((err) => this.post({ type: "notice", kind: "sessions", text: err.message }));
    }
    if (msg.type === "send") {
      const text = String(msg.text || "").trim();
      if (!text) {
        return;
      }
      const queueId = typeof msg.queueId === "string" ? msg.queueId : "";
      return this.host.ensureStarted().then(() => {
        this.host.sendChat(text, queueId, msg.chatId);
      }).catch((err) => {
        this.post({ type: "notice", text: err.message || String(err) });
        this.post({ type: "restoreInput", text, queueId, chatId: msg.chatId });
      });
    }
    if (msg.type === "pickModel") {
      vscode.commands.executeCommand("gogen.pickModel");
      return;
    }
    if (msg.type === "openSettings") {
      vscode.commands.executeCommand("gogen.settings");
      return;
    }
    if (msg.type === "openBoard") {
      vscode.commands.executeCommand("gogen.board");
      return;
    }
    if (msg.type === "openWorkspace") {
      vscode.commands.executeCommand("gogen.workspace");
      return;
    }
    if (msg.type === "setMode") {
      try {
        this.host.setMode(msg.mode);
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "pickThinking") {
      this.host.pickThinking();
      return;
    }
    if (msg.type === "queueSendNow") {
      try {
        this.host.sendQueueNow(msg.id);
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "queueRemove") {
      try {
        this.host.removeQueued(msg.id);
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "cancel") {
      try {
        this.host.cancelTurn();
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "compact") {
      try {
        this.host.compact();
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "setupEndpoint") {
      try {
        this.host.saveProvider("default", String(msg.baseUrl || "").trim(), String(msg.apiKey || ""));
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "setupModel") {
      try {
        this.host.pickModel(msg.provider, msg.id);
      } catch (err) {
        this.post({ type: "notice", text: err.message });
      }
      return;
    }
    if (msg.type === "setupMcp") {
      this.host.enableMcpAndRestart();
      return;
    }
    if (msg.type === "pathAnswer") {
      this.host.answerPath(msg.id, msg.allow === true);
      return;
    }
    if (msg.type === "openFile") {
      this.host.openChatFile(msg.path, msg.line, msg.end);
      return;
    }
    if (msg.type === "copiedText") {
      const text = String(msg.text || "");
      if (text) vscode.env.clipboard.writeText(text);
    }
  }

  copySelection() {
    this.post({ type: "copySelection" });
  }

  post(msg) {
    this.view?.webview.postMessage(msg);
  }
}

function chatHtml(webview) {
  const nonce = webviewNonce();
  const csp = [
    "default-src 'none'",
    `style-src ${webview.cspSource} 'nonce-${nonce}'`,
    `script-src 'nonce-${nonce}'`,
  ].join("; ");
  return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${csp}">
<style nonce="${nonce}">
  :root {
    color-scheme: light dark;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    height: 100vh;
    display: flex;
    flex-direction: column;
    font-family: var(--vscode-font-family);
    font-size: 13px;
    color: var(--vscode-foreground);
    background: var(--vscode-sideBar-background);
  }
  button { font: inherit; cursor: pointer; }
  button:disabled { opacity: 0.45; cursor: default; }
  button:focus-visible { outline: 1px solid var(--vscode-focusBorder); outline-offset: -1px; }
  #top {
    position: relative;
    z-index: 2;
    display: flex;
    align-items: center;
    gap: 2px;
    padding: 7px 8px 7px 12px;
    border-bottom: 1px solid var(--vscode-sideBarSectionHeader-border, var(--vscode-panel-border));
  }
  #brand { flex: 1; min-width: 0; }
  #chat-title, .chat-label {
    display: block;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  #chat-title {
    font-weight: 600;
    line-height: 18px;
  }
  #status {
    display: block;
    margin-top: 1px;
    font-size: 11px;
    line-height: 1.3;
    color: var(--vscode-descriptionForeground);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  #status.error { color: var(--vscode-errorForeground); }
  #top .icon { color: var(--vscode-foreground); }
  #history-btn[aria-expanded="true"] { background: var(--vscode-toolbar-activeBackground); }
  #history {
    position: absolute;
    top: calc(100% + 3px);
    right: 8px;
    width: min(390px, calc(100% - 16px));
    padding: 5px;
    border: 1px solid var(--vscode-widget-border, var(--vscode-panel-border));
    border-radius: 9px;
    background: var(--vscode-quickInput-background, var(--vscode-editorWidget-background));
    color: var(--vscode-quickInput-foreground, var(--vscode-foreground));
    box-shadow: 0 6px 18px var(--vscode-widget-shadow);
  }
  #history-search {
    width: 100%;
    box-sizing: border-box;
    border-radius: 5px;
    border: 1px solid var(--vscode-input-border, transparent);
    font: inherit;
    padding: 6px 8px;
    color: var(--vscode-input-foreground);
    background: var(--vscode-input-background);
  }
  #history-search:focus { outline: 1px solid var(--vscode-focusBorder); }
  #history-list { max-height: min(52vh, 360px); overflow-y: auto; }
  .chat-row {
    display: flex;
    align-items: center;
    width: 100%;
    gap: 8px;
    padding: 7px 8px;
    border: 0;
    border-radius: 5px;
    color: inherit;
    background: transparent;
    text-align: left;
  }
  .chat-row:hover, .chat-row:focus-visible { background: var(--vscode-list-hoverBackground); }
  .chat-row[aria-current="true"] { background: var(--vscode-list-inactiveSelectionBackground); }
  .chat-label { flex: 1; min-width: 0; }
  .chat-meta, .section-label { color: var(--vscode-descriptionForeground); font-size: 11px; }
  .section-label { padding: 8px; font-weight: 600; }
  #history-new { margin-top: 4px; color: var(--vscode-textLink-foreground); }
  #recent { display: none; }
  #log:empty + #recent:not([hidden]) {
    display: block;
    padding: 0 12px 14px;
    max-height: 38%;
    overflow: auto;
  }
  #menu-btn, .icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 4px;
    width: 26px;
    height: 26px;
    padding: 0;
    border: 0;
    border-radius: 7px;
    background: transparent;
    color: var(--vscode-descriptionForeground);
  }
  #menu-btn:hover, .icon:hover:not(:disabled) {
    background: color-mix(in srgb, var(--vscode-foreground) 8%, transparent);
    color: var(--vscode-foreground);
  }
  #think.on { color: var(--vscode-textLink-foreground); }
  #think { width: auto; padding: 0 6px; }
  #menu {
    position: absolute;
    top: 100%;
    right: 8px;
    z-index: 5;
    display: flex;
    flex-direction: column;
    min-width: 180px;
    padding: 4px;
    border-radius: 10px;
    border: 1px solid var(--vscode-menu-border, var(--vscode-widget-border));
    background: var(--vscode-menu-background, var(--vscode-editorWidget-background));
    color: var(--vscode-menu-foreground, var(--vscode-foreground));
    box-shadow: 0 10px 28px color-mix(in srgb, #000 28%, transparent);
  }
  #menu[hidden] { display: none; }
  #menu button {
    display: block;
    width: 100%;
    text-align: left;
    border: 0;
    border-radius: 6px;
    padding: 6px 8px;
    background: transparent;
    color: inherit;
  }
  #menu button:hover { background: var(--vscode-menu-selectionBackground, var(--vscode-list-hoverBackground)); }
  #stage {
    position: relative;
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
  }
  #log {
    flex: 1;
    overflow: auto;
    display: flex;
    flex-direction: column;
    gap: 10px;
    padding: 12px 12px 8px;
  }
  #log:empty {
    align-items: center;
    justify-content: center;
  }
  .msg { white-space: pre-wrap; word-break: break-word; line-height: 1.45; }
  .user {
    align-self: flex-end;
    max-width: 88%;
    padding: 8px 10px;
    border-radius: 12px;
    background: color-mix(in srgb, var(--vscode-foreground) 6%, var(--vscode-sideBar-background));
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 9%, transparent);
  }
  /* Queued sends sit outside the scrolling transcript, so a later token
     cannot push them up into the reply that is still being written. */
  #queue {
    display: flex;
    flex-direction: column;
    align-items: flex-end;
    gap: 6px;
    padding: 0 12px 8px;
  }
  #queue:empty { display: none; padding: 0; }
  .queue-actions {
    display: flex;
    justify-content: flex-end;
    gap: 6px;
    margin-top: 6px;
  }
  .queue-actions button {
    font: inherit;
    font-size: 11px;
    border-radius: 999px;
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 28%, transparent);
    background: transparent;
    color: var(--vscode-foreground);
    padding: 1px 8px;
    cursor: pointer;
  }
  .assistant {
    align-self: stretch;
    padding: 8px 10px;
    border-radius: 12px 12px 12px 4px;
    background: color-mix(in srgb, var(--vscode-foreground) 7%, transparent);
    line-height: 1.5;
    white-space: normal;
  }
  .assistant p { margin: 0 0 0.55em; }
  .assistant p:last-child { margin-bottom: 0; }
  .assistant .md-h { font-weight: 650; margin-top: 0.7em; }
  .assistant ul, .assistant ol { margin: 0.15em 0 0.55em; padding-left: 1.15em; }
  .assistant li { margin: 0.12em 0; }
  .assistant code {
    font-family: var(--vscode-editor-font-family);
    font-size: 12px;
    padding: 0 4px;
    border-radius: 4px;
    background: color-mix(in srgb, var(--vscode-foreground) 10%, transparent);
  }
  .assistant pre {
    margin: 0.35em 0;
    padding: 8px;
    overflow: auto;
    border-radius: 8px;
    background: var(--vscode-editor-background);
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 12%, transparent);
  }
  .assistant pre code { background: none; padding: 0; }
  .assistant .file-link {
    font: inherit;
    font-family: var(--vscode-editor-font-family);
    font-size: 12px;
    color: var(--vscode-textLink-foreground);
    background: color-mix(in srgb, var(--vscode-textLink-foreground) 14%, transparent);
    border: 0;
    border-radius: 4px;
    padding: 0 4px;
    cursor: pointer;
  }
  .assistant .file-link:hover { text-decoration: underline; }
  .assistant .md-table {
    overflow-x: auto;
    margin: 0.35em 0 0.55em;
  }
  .assistant table {
    border-collapse: collapse;
    width: max-content;
    max-width: 100%;
    font-size: 12px;
  }
  .assistant th, .assistant td {
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 18%, transparent);
    padding: 3px 6px;
    text-align: left;
    vertical-align: top;
  }
  .assistant th {
    font-weight: 650;
    background: color-mix(in srgb, var(--vscode-foreground) 8%, transparent);
  }
  .thinking {
    align-self: stretch;
    padding: 8px 10px;
    border-radius: 10px;
    border-left: 2px solid color-mix(in srgb, var(--vscode-foreground) 28%, transparent);
    color: var(--vscode-descriptionForeground);
    background: color-mix(in srgb, var(--vscode-foreground) 4%, transparent);
    font-size: 12px;
  }
  .thinking::before {
    content: "Thinking";
    display: block;
    margin-bottom: 3px;
    font-size: 10px;
    letter-spacing: 0.08em;
    text-transform: uppercase;
  }
  .tool {
    align-self: stretch;
    border-radius: 8px;
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 10%, transparent);
    background: color-mix(in srgb, var(--vscode-foreground) 8%, var(--vscode-editor-background));
    color: var(--vscode-descriptionForeground);
    font-family: var(--vscode-editor-font-family);
    font-size: 11px;
    line-height: 1.35;
  }
  .tool-head { padding: 4px 8px; }
  .tool.failed .tool-head { color: var(--vscode-errorForeground); }
  .tool-body {
    margin: 0;
    padding: 0 8px 6px;
    white-space: pre-wrap;
    word-break: break-word;
    font: inherit;
    max-height: 140px;
    overflow: auto;
  }
  .tool-body:empty { display: none; }
  body.tools-collapsed .tool-body { display: none; }
  #tools {
    align-self: flex-start;
    margin: 0 10px 6px;
    border: 0;
    border-radius: 999px;
    padding: 3px 10px;
    background: color-mix(in srgb, var(--vscode-foreground) 8%, transparent);
    color: var(--vscode-foreground);
    font: inherit;
    font-size: 11px;
  }
  #tools[hidden] { display: none; }
  .notice { color: var(--vscode-descriptionForeground); font-size: 12px; }
  #condensed {
    display: flex;
    gap: 6px;
    align-items: center;
    margin: 0 10px 6px;
    padding: 6px 8px;
    border-radius: 8px;
    font-size: 12px;
    background: var(--vscode-inputValidation-warningBackground, var(--vscode-editorWarning-background));
  }
  #condensed[hidden] { display: none; }
  #condensed span { flex: 1; overflow-wrap: anywhere; }
  #dismiss {
    border: 0;
    border-radius: 6px;
    padding: 2px 8px;
    background: transparent;
    color: var(--vscode-foreground);
  }
  form { margin: 0; padding: 0 10px 10px; }
  #box {
    border: 1px solid var(--vscode-widget-border, var(--vscode-panel-border));
    border-radius: 14px;
    background: var(--vscode-input-background);
  }
  #box:focus-within { border-color: var(--vscode-focusBorder); }
  textarea {
    display: block;
    width: 100%;
    min-height: 52px;
    max-height: 140px;
    margin: 0;
    padding: 10px 12px 2px;
    border: 0;
    resize: none;
    outline: none;
    background: transparent;
    color: inherit;
    font: inherit;
    line-height: 1.4;
  }
  textarea::placeholder { color: var(--vscode-input-placeholderForeground); }
  #row {
    display: flex;
    align-items: center;
    gap: 4px;
    padding: 4px 6px 6px;
  }
  .pill {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    max-width: 42%;
    height: 26px;
    padding: 0 8px;
    border: 0;
    border-radius: 999px;
    background: color-mix(in srgb, var(--vscode-foreground) 8%, transparent);
    color: var(--vscode-foreground);
  }
  .pill:hover:not(:disabled) { background: color-mix(in srgb, var(--vscode-foreground) 14%, transparent); }
  .pill span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .pill::after {
    content: "";
    flex: 0 0 auto;
    border: 3px solid transparent;
    border-top-color: currentColor;
    transform: translateY(1px);
    opacity: 0.7;
  }
  #mode, #ctx, #index-spin, #think, #cancel, #send { flex-shrink: 0; }
  #model { min-width: 0; }
  #rate {
    flex: 1;
    min-width: 0;
    font-size: 11px;
    color: var(--vscode-descriptionForeground);
    font-variant-numeric: tabular-nums;
  }
  #ctx {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    color: var(--vscode-descriptionForeground);
    font-variant-numeric: tabular-nums;
    cursor: default;
  }
  #ctx-provisional:not([hidden]) { display: block; font-size: 10px; }
  #ring {
    width: 13px;
    height: 13px;
    border-radius: 50%;
    background: conic-gradient(var(--ring, var(--vscode-textLink-foreground)) var(--pct, 0%), color-mix(in srgb, var(--vscode-foreground) 16%, transparent) 0);
  }
  #index-spin {
    width: 13px;
    height: 13px;
    box-sizing: border-box;
    border-radius: 50%;
    border: 2px solid color-mix(in srgb, var(--vscode-foreground) 16%, transparent);
    border-top-color: var(--vscode-textLink-foreground);
    animation: index-spin 0.8s linear infinite;
  }
  #index-spin[hidden] { display: none; }
  @keyframes index-spin { to { transform: rotate(360deg); } }
  #ctx[data-tone="warning"] { color: var(--vscode-editorWarning-foreground); --ring: var(--vscode-editorWarning-foreground); }
  #ctx[data-tone="danger"] { color: var(--vscode-errorForeground); --ring: var(--vscode-errorForeground); }
  #cancel[hidden], #think[hidden] { display: none; }
  #send {
    width: 26px;
    height: 26px;
    padding: 0;
    border: 0;
    border-radius: 50%;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    background: var(--vscode-button-background);
    color: var(--vscode-button-foreground);
  }
  #send:hover:not(:disabled) { background: var(--vscode-button-hoverBackground); }
  #setup {
    position: absolute;
    inset: 0;
    z-index: 4;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
    background: color-mix(in srgb, var(--vscode-sideBar-background) 92%, transparent);
  }
  #setup[hidden] { display: none; }
  .setup-card {
    width: min(100%, 360px);
    display: flex;
    flex-direction: column;
    gap: 12px;
    padding: 14px;
    border-radius: 16px;
    background: var(--vscode-editor-background);
    border: 1px solid color-mix(in srgb, var(--vscode-foreground) 12%, transparent);
  }
  .setup-steps { display: flex; gap: 6px; }
  .setup-steps span {
    flex: 1;
    padding: 4px 0;
    border-radius: 999px;
    text-align: center;
    font-size: 11px;
    color: var(--vscode-descriptionForeground);
    background: color-mix(in srgb, var(--vscode-foreground) 6%, transparent);
  }
  .setup-steps .done { color: var(--vscode-foreground); }
  .setup-steps .now {
    color: var(--vscode-button-foreground);
    background: var(--vscode-button-background);
  }
  .setup-card h2 { margin: 0; font-size: 14px; font-weight: 650; }
  .setup-card p { margin: 0; font-size: 12px; line-height: 1.4; color: var(--vscode-descriptionForeground); }
  .setup-card label { display: flex; flex-direction: column; gap: 4px; font-size: 11px; color: var(--vscode-descriptionForeground); }
  .setup-card input, .setup-card select {
    width: 100%;
    padding: 6px 8px;
    border-radius: 8px;
    border: 1px solid var(--vscode-input-border, transparent);
    background: var(--vscode-input-background);
    color: var(--vscode-input-foreground);
    font: inherit;
  }
  .setup-card button.primary {
    align-self: flex-start;
    padding: 6px 12px;
    border: 0;
    border-radius: 999px;
    background: var(--vscode-button-background);
    color: var(--vscode-button-foreground);
  }
  .setup-card button.primary:hover:not(:disabled) { background: var(--vscode-button-hoverBackground); }
  #setup-note { min-height: 1.2em; }
  #path-ask {
    position: fixed;
    inset: 0;
    z-index: 30;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
    background: color-mix(in srgb, var(--vscode-sideBar-background) 35%, transparent);
  }
  #path-ask[hidden] { display: none; }
  .path-card {
    width: 100%;
    max-width: 360px;
    padding: 14px;
    border: 1px solid var(--vscode-widget-border, var(--vscode-panel-border));
    border-radius: 8px;
    background: var(--vscode-editorWidget-background, var(--vscode-sideBar-background));
    box-shadow: 0 8px 24px color-mix(in srgb, black 35%, transparent);
  }
  .path-card h2 { margin: 0 0 8px; font-size: 13px; font-weight: 600; }
  #path-ask-file {
    margin: 0 0 12px;
    white-space: pre-wrap;
    word-break: break-all;
    font-family: var(--vscode-editor-font-family);
    font-size: 12px;
  }
  .path-actions { display: flex; justify-content: flex-end; gap: 8px; }
  .path-actions button {
    padding: 4px 12px;
    border: 1px solid var(--vscode-button-border, transparent);
    border-radius: 4px;
    background: var(--vscode-button-secondaryBackground);
    color: var(--vscode-button-secondaryForeground);
  }
  .path-actions button.primary {
    background: var(--vscode-button-background);
    color: var(--vscode-button-foreground);
  }
  @media (prefers-reduced-motion: reduce) {
    #index-spin { animation: none; }
  }
</style>
</head>
<body>
<div id="path-ask" hidden role="dialog" aria-modal="true" aria-labelledby="path-ask-title">
  <div class="path-card">
    <h2 id="path-ask-title">GoGen wants to use a path outside this workspace</h2>
    <p id="path-ask-file"></p>
    <div class="path-actions">
      <button id="path-deny" type="button">Deny</button>
      <button id="path-allow" type="button" class="primary">Allow</button>
    </div>
  </div>
</div>
<div id="top">
  <div id="brand">
    <div id="chat-title" aria-live="polite">New Chat</div>
    <div id="status" role="status">Starting…</div>
  </div>
  <button id="new-chat" class="icon" type="button" aria-label="New Chat" title="New Chat" disabled>
    <svg viewBox="0 0 16 16" width="16" height="16" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" aria-hidden="true"><path d="M8 2v12M2 8h12"/></svg>
  </button>
  <button id="history-btn" class="icon" type="button" aria-label="Chat History" aria-expanded="false" aria-controls="history" title="Chat History" disabled>
    <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round" stroke-linecap="round" aria-hidden="true"><path d="M1.5 2.7V6h3.3M1.9 6a6.2 6.2 0 1 1 .2 4.5M8 4.6V8l2.4 1.6"/></svg>
  </button>
  <section id="history" aria-label="Chat History" hidden>
    <input id="history-search" type="search" aria-label="Search chats" placeholder="Search chats…" autocomplete="off">
    <button id="history-new" class="chat-row" type="button">＋ New Chat</button>
    <div id="history-list" aria-live="polite"></div>
  </section>
  <button id="menu-btn" type="button" aria-label="More" aria-expanded="false" title="Compact context, settings, board, folder">
    <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true"><circle cx="3.5" cy="8" r="1.15" fill="currentColor"/><circle cx="8" cy="8" r="1.15" fill="currentColor"/><circle cx="12.5" cy="8" r="1.15" fill="currentColor"/></svg>
  </button>
  <div id="menu" hidden>
    <button id="compact" type="button" disabled>Compact context</button>
    <button id="settings" type="button">Settings</button>
    <button id="board" type="button">Board</button>
    <button id="workspace" type="button">Folder</button>
  </div>
</div>
<div id="stage">
<div id="log"></div>
<section id="recent" aria-label="Recent chats" hidden></section>
<div id="queue"></div>
<button id="tools" type="button" hidden>Hide tools</button>
<div id="condensed" role="status" hidden>
  <span></span>
  <button id="dismiss" type="button">Dismiss</button>
</div>
<form id="form">
  <div id="box">
    <textarea id="input" rows="1" aria-label="Message GoGen" placeholder="Ask a question or describe a change…"></textarea>
    <div id="row">
      <button id="mode" class="pill" type="button" disabled><span id="mode-label">Act</span></button>
      <button id="model" class="pill" type="button" disabled title="Choose a model"><span id="model-label">Choose a model</span></button>
      <span id="rate"></span>
      <span id="index-spin" hidden title="Updating the code index"></span>
      <span id="ctx" title="Context usage"><i id="ring"></i><span><span id="ctx-label">—</span><small id="ctx-provisional" hidden>provisional</small></span></span>
      <button id="think" class="icon" type="button" disabled hidden title="Thinking level">
        <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path fill="currentColor" d="M8.1 1.8a5.7 5.7 0 1 0 6.1 7.2A4.5 4.5 0 0 1 8.1 1.8z"/></svg>
        <span id="think-label">Off</span>
      </button>
      <button id="cancel" class="icon" type="button" hidden title="Cancel (Esc)">
        <svg viewBox="0 0 16 16" width="12" height="12" aria-hidden="true"><rect x="4" y="4" width="8" height="8" rx="1.4" fill="currentColor"/></svg>
      </button>
      <button id="send" type="submit" disabled title="Send" aria-label="Send">
        <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path fill="currentColor" d="M8 2.8 3.2 7.7h2.7v5.5h2.2V7.7h2.7L8 2.8z"/></svg>
      </button>
    </div>
  </div>
</form>
<div id="setup" hidden>
  <div class="setup-card">
    <div class="setup-steps">
      <span id="setup-mark-endpoint">Endpoint</span>
      <span id="setup-mark-model">Model</span>
      <span id="setup-mark-mcp">MCP</span>
    </div>
    <div id="setup-endpoint">
      <h2>Endpoint</h2>
      <p>An OpenAI-compatible base URL. Leave the key blank to keep one that is already saved.</p>
      <label>Base URL<input id="setup-url" type="url" placeholder="https://api.example.com/v1" autocomplete="off"></label>
      <label>API key<input id="setup-key" type="password" placeholder="API key" autocomplete="off"></label>
      <button id="setup-save-endpoint" class="primary" type="button">Continue</button>
    </div>
    <div id="setup-model" hidden>
      <h2>Model</h2>
      <p>The model for this session. A saved model is selected on its own.</p>
      <select id="setup-models"></select>
      <label id="setup-model-typed">Model id<input id="setup-model-id" placeholder="model id" autocomplete="off"></label>
      <button id="setup-save-model" class="primary" type="button">Continue</button>
    </div>
    <div id="setup-mcp" hidden>
      <h2>MCP</h2>
      <p>MCP lets the agent open files in this editor. Turning it on restarts gogen.</p>
      <button id="setup-mcp-on" class="primary" type="button">Turn on MCP</button>
    </div>
    <p id="setup-note"></p>
  </div>
</div>
</div>
<script nonce="${nonce}">
const vscodeApi = acquireVsCodeApi();
const status = document.getElementById("status");
const log = document.getElementById("log");
const queueEl = document.getElementById("queue");
const input = document.getElementById("input");
const send = document.getElementById("send");
const modelBtn = document.getElementById("model");
const modelLabel = document.getElementById("model-label");
const modeBtn = document.getElementById("mode");
const modeLabel = document.getElementById("mode-label");
const thinkBtn = document.getElementById("think");
const thinkLabel = document.getElementById("think-label");
const cancelBtn = document.getElementById("cancel");
const rateEl = document.getElementById("rate");
const indexSpin = document.getElementById("index-spin");
const ctxEl = document.getElementById("ctx");

function setIndexSpin(phase, line) {
  const updating = phase === "walking" || phase === "embedding" || phase === "writing";
  indexSpin.hidden = !updating;
  indexSpin.title = updating && line ? line : "Updating the code index";
}
const ctxLabel = document.getElementById("ctx-label");
const ctxProvisional = document.getElementById("ctx-provisional");
const ring = document.getElementById("ring");
const condensedEl = document.getElementById("condensed");
const menu = document.getElementById("menu");
const menuBtn = document.getElementById("menu-btn");
const chatTitle = document.getElementById("chat-title");
const newChatBtn = document.getElementById("new-chat");
const historyBtn = document.getElementById("history-btn");
const historyPanel = document.getElementById("history");
const historySearch = document.getElementById("history-search");
const historyList = document.getElementById("history-list");
const recent = document.getElementById("recent");
const drafts = new Map();
let chatId = "";
let chats = [];
let switching = false;
let historyLoading = false;
let historyTimer;
const toolToggle = document.getElementById("tools");
const savedView = vscodeApi.getState() || {};
let toolsCollapsed = !!savedView.toolsCollapsed;
let live = null;
let connReady = false;
let currentModel = "";
let currentProvider = "default";
let currentMode = "act";
let contextData = null;
let catalog = [];
let lastCondensed = "";
let turnActive = false;
let serverQueue = [];

// pending-sends:begin
// pendingSendsTracker keeps the sends gogen has not answered yet, oldest
// first. gogen answers each send once: a queue_update that lists it, the
// user_acked of the turn it started, or a response. A response that names a
// queue id answers that send. Any other response outside a turn answers the
// oldest send, because gogen handles sends in order. The tracker only decides.
// The view draws.
function pendingSendsTracker() {
  const sends = new Map();
  // user_acked frames still owed to turns a queue_update reported as started.
  let startedAcks = 0;
  function take(id) {
    const text = sends.get(id);
    sends.delete(id);
    return { id, text };
  }
  function oldest() {
    const first = sends.keys().next();
    return first.done ? null : take(first.value);
  }
  return {
    add(id, text) {
      sends.set(id, text);
    },
    list() {
      return Array.from(sends, ([id, text]) => ({ id, text }));
    },
    // queue settles the sends a queue frame lists, queued or started.
    queue(items, left) {
      for (const it of items || []) sends.delete(it.id);
      for (const id of left || []) sends.delete(id);
      if (left && left.length) startedAcks++;
    },
    // acked returns the send whose turn started without being queued, or
    // null when the ack belongs to a turn a queue frame already started.
    acked() {
      if (startedAcks > 0) {
        startedAcks--;
        return null;
      }
      return oldest();
    },
    // replied returns the send a response answers, or null when the
    // response belongs to the running turn. failed means the send did not
    // run: gogen's refusals and errors start with "Error:".
    replied(queueId, reply, turnRunning) {
      let sent = null;
      if (queueId) sent = sends.has(queueId) ? take(queueId) : null;
      else if (!turnRunning && startedAcks === 0) sent = oldest();
      if (sent) sent.failed = String(reply || "").startsWith("Error:");
      return sent;
    },
    drop(id) {
      sends.delete(id);
    },
    turnEnded() {
      startedAcks = 0;
    },
    reset() {
      sends.clear();
      startedAcks = 0;
    },
  };
}
// pending-sends:end

const pending = pendingSendsTracker();

function setChatTitle(text) {
  const title = String(text || "").replace(/\\s+/g, " ").trim().slice(0, 120) || "New Chat";
  chatTitle.textContent = title;
  chatTitle.title = title;
}

function closeHistory() {
  clearTimeout(historyTimer);
  historyPanel.hidden = true;
  historyBtn.setAttribute("aria-expanded", "false");
}

function chatAction(type, id) {
  if (switching) return;
  closeHistory();
  setMenu(false);
  if (type === "openChat" && id === chatId) {
    input.focus();
    return;
  }
  vscodeApi.postMessage({ type, id });
}

function chatRow(item) {
  const row = document.createElement("button");
  row.type = "button";
  row.className = "chat-row";
  row.disabled = switching;
  const label = document.createElement("span");
  label.className = "chat-label";
  label.textContent = item.label || "Untitled chat";
  const meta = document.createElement("span");
  meta.className = "chat-meta";
  const date = new Date(item.updatedAt);
  const valid = Number.isFinite(date.getTime());
  const today = valid && date.toDateString() === new Date().toDateString();
  const when = !valid ? "" : today
    ? date.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
    : date.toLocaleDateString([], { month: "short", day: "numeric" });
  const current = item.id === chatId;
  row.setAttribute("aria-current", String(current));
  meta.textContent = current ? "Current" : item.running ? "Running" : when;
  row.title = label.textContent + (valid ? " · " + date.toLocaleString() : "");
  row.append(label, meta);
  row.addEventListener("click", () => chatAction("openChat", item.id));
  return row;
}

function paintChats() {
  const others = chats.filter((item) => item.id !== chatId).slice(0, 3);
  recent.hidden = !others.length;
  const heading = document.createElement("div");
  heading.className = "section-label";
  heading.textContent = "Recent chats";
  recent.replaceChildren(heading, ...others.map(chatRow));
  if (historyPanel.hidden) return;
  const query = historySearch.value.trim().toLowerCase();
  const rows = chats.filter((item) => (item.label || "Untitled chat").toLowerCase().includes(query));
  historyList.replaceChildren(...rows.map(chatRow));
  if (!rows.length) {
    const note = document.createElement("div");
    note.className = "section-label";
    note.textContent = historyLoading ? "Loading chats…" : query ? "No matching chats" : "No saved chats yet";
    historyList.append(note);
  }
}

function showHistory() {
  setMenu(false);
  historyPanel.hidden = false;
  historyBtn.setAttribute("aria-expanded", "true");
  historySearch.value = "";
  historyLoading = true;
  paintChats();
  historySearch.focus();
  clearTimeout(historyTimer);
  historyTimer = setTimeout(() => {
    historyLoading = false;
    if (!chats.length) historyList.textContent = "Could not load chats. Try again.";
  }, 10000);
}

function changeChat(id) {
  if (id === chatId) return;
  const previous = chatId;
  if (previous && input.value) drafts.set(previous, input.value);
  chatId = id;
  if (previous) {
    input.value = drafts.get(id) || "";
    drafts.delete(id);
    fitInput();
  }
  closeHistory();
  setChatTitle("");
  serverQueue = [];
  contextData = null;
  setModel();
  lastCondensed = "";
  condensedEl.hidden = true;
  paintContext();
  setTurn(false);
  renderHistory([]);
  paintChats();
  refreshSend();
}

function setStatus(state, text) {
  status.textContent = text;
  status.className = state === "error" || state === "closed" ? "error" : "";
  connReady = state === "ready";
  if (state === "starting") {
    closeHistory();
    drafts.clear();
    chats = [];
    recent.hidden = true;
    switching = false;
    chatId = "";
    setChatTitle("");
    serverQueue = [];
    renderHistory([]);
    contextData = null;
    catalog = [];
    setModel();
    lastCondensed = "";
    condensedEl.hidden = true;
    paintContext();
    setTurn(false);
  }
  refreshSend();
}

function formatTokens(n) {
  if (!n || n <= 0) return "—";
  if (n < 1000) return String(n);
  const whole = Math.floor(n / 1000);
  const frac = Math.floor((n % 1000) / 100);
  return frac === 0 ? whole + "k" : whole + "." + frac + "k";
}

function formatCost(usd) {
  if (usd < 0.01) return "$" + usd.toFixed(4);
  if (usd < 1) return "$" + usd.toFixed(3);
  return "$" + usd.toFixed(2);
}

function paintContext() {
  const data = contextData || {};
  const used = data.usedTokens || 0;
  const row = catalog.find((m) => m && m.id === currentModel && (m.provider || "default") === currentProvider);
  const limit = data.contextLimit || data.provisionalLimit || row?.contextLimit || 0;
  const prefix = data.contextLimit ? "" : "~";
  ctxProvisional.hidden = !!data.contextLimit || !data.provisionalLimit;
  let pct = 0;
  if (limit <= 0) {
    ctxLabel.textContent = "—";
    ctxEl.removeAttribute("data-tone");
    ctxEl.title = "Context usage unknown";
  } else if (used <= 0) {
    ctxLabel.textContent = "—/" + prefix + formatTokens(limit);
    ctxEl.removeAttribute("data-tone");
  } else {
    pct = Math.min(100, Math.round((used / limit) * 100));
    ctxLabel.textContent = prefix + pct + "%";
    if (pct >= 90) ctxEl.setAttribute("data-tone", "danger");
    else if (pct >= 75) ctxEl.setAttribute("data-tone", "warning");
    else ctxEl.removeAttribute("data-tone");
  }
  if (limit || used || data.warnNearCompact || data.contextHint) ctxEl.title = contextTitle(data, limit, row);
  ring.style.setProperty("--pct", pct + "%");
}

function contextTitle(data, limit, price) {
  const lines = ["Context"];
  if (data.warnNearCompact) lines.push("Context is nearly full.");
  if (data.contextHint) lines.push(data.contextHint);
  lines.push("Used: " + (data.usedTokens ? formatTokens(data.usedTokens) : "— (nothing counted yet)"));
  if (data.usageSource || data.usedSource) lines.push("Usage source: " + (data.usageSource || data.usedSource));
  if (limit) {
    lines.push("Limit: " + limit.toLocaleString() + (data.contextLimit ? "" : " (provisional)"));
    const source = data.contextSource || (!data.contextLimit && !data.provisionalLimit ? "catalog" : "");
    if (source) lines.push("Window source: " + source);
  }
  if (typeof data.reserveTokens === "number") lines.push("Response reserve: " + data.reserveTokens.toLocaleString() + " tokens");
  if (data.promptTokens) lines.push("Prompt: " + formatTokens(data.promptTokens));
  if (data.completionTokens) lines.push("Completion: " + formatTokens(data.completionTokens));
  if (data.cachedTokens) lines.push("Cached: " + formatTokens(data.cachedTokens));
  if (data.compactAt) lines.push("Compact at: " + formatTokens(data.compactAt));
  if (data.messageCount) lines.push("Messages: " + data.messageCount);
  const prompt = data.totalPromptTokens || 0;
  const completion = data.totalCompletionTokens || 0;
  const cached = data.totalCachedTokens || 0;
  const turns = data.totalTurns || 0;
  if (turns || prompt) {
    lines.push("Session: " + formatTokens(prompt + completion) + " · " + turns + " turns");
    if (price && (price.inputPricePer1M || price.outputPricePer1M)) {
      const billable = Math.max(0, prompt - cached);
      const cost = (billable / 1e6) * (price.inputPricePer1M || 0)
        + (cached / 1e6) * (price.cachedPricePer1M || 0)
        + (completion / 1e6) * (price.outputPricePer1M || 0);
      lines.push("Est. cost: " + formatCost(cost));
    }
  }
  return lines.join("\\n");
}

function setModeLabel(mode) {
  currentMode = (mode || "act").toLowerCase() === "plan" ? "plan" : "act";
  modeLabel.textContent = currentMode === "plan" ? "Plan" : "Act";
  modeBtn.disabled = !connReady;
  modeBtn.title = currentMode === "plan" ? "Plan mode. Click for Act." : "Act mode. Click for Plan.";
}

function setThink(level, efforts, unsupported) {
  if (unsupported) {
    thinkBtn.hidden = true;
    return;
  }
  thinkBtn.hidden = false;
  thinkBtn.disabled = !connReady;
  const value = level || "off";
  const label = value === "off" ? "Off" : value.charAt(0).toUpperCase() + value.slice(1);
  thinkLabel.textContent = label;
  thinkBtn.title = "Thinking: " + label;
  thinkBtn.classList.toggle("on", value !== "off");
}

function setTurn(active) {
  turnActive = !!active;
  cancelBtn.hidden = !turnActive;
  if (!turnActive) {
    rateEl.textContent = "";
    // A turn that failed before its user_acked owes nothing after it ends.
    pending.turnEnded();
  }
}

function setRate(tokensPerSec) {
  const n = Number(tokensPerSec) || 0;
  rateEl.textContent = turnActive && n >= 1 ? Math.round(n) + " tok/s" : "";
}

function refreshSend() {
  const disabled = !connReady || !chatId || switching;
  send.disabled = disabled || !currentModel;
  newChatBtn.disabled = historyBtn.disabled = disabled;
  document.getElementById("compact").disabled = disabled;
  cancelBtn.disabled = disabled;
  modelBtn.disabled = modeBtn.disabled = disabled;
  thinkBtn.disabled = disabled || thinkBtn.hidden;
}

function setModel(label, model, provider) {
  currentModel = model || "";
  currentProvider = provider || "default";
  const text = label || "Choose a model";
  modelLabel.textContent = text;
  modelBtn.title = text;
  refreshSend();
}

// scroll-defer:begin
// scheduleScroll coalesces the scroll-to-bottom write. Called for every
// appended message and every token frame, a naive scrollTop assignment
// forces the browser to lay out the whole log on every call — the
// browser already pays one layout pass per frame, so defer the write to
// one setTimeout per frame and let the browser batch it.
let scrollScheduled = false;
function scheduleScroll() {
  if (scrollScheduled) return;
  scrollScheduled = true;
  setTimeout(() => {
    scrollScheduled = false;
    log.scrollTop = log.scrollHeight;
  }, 0);
}
// scroll-defer:end

function fitInput() {
  if (!input.value) {
    input.style.height = "";
    return;
  }
  input.style.height = Math.min(Math.max(input.scrollHeight, 52), 140) + "px";
}

function isFilePath(s) {
  if (!s || s.length > 300 || /[\\s<>"|?*]/.test(s)) return false;
  if (/^[a-z][a-z0-9+.-]*:\\/\\//i.test(s)) return false;
  if (s.split("/").indexOf("..") >= 0 || s.split("\\\\").indexOf("..") >= 0) return false;
  return /[\\\\/]/.test(s) || /\\.[A-Za-z][A-Za-z0-9]{0,9}$/.test(s);
}

function linkPlainRefs(parent) {
  const re = /((?:[\\w.-]+[\\\\/])+[\\w.-]+\\.[A-Za-z][A-Za-z0-9]{0,9}|[\\w.-]+\\.[A-Za-z][A-Za-z0-9]{0,9})\\s+\\((?:around\\s+)?lines?\\s+(\\d+)(?:\\s*[-–—]\\s*(\\d+))?\\)/g;
  const nodes = [];
  parent.childNodes.forEach((node) => {
    if (node.nodeType === 3) nodes.push(node);
  });
  nodes.forEach((node) => {
    const text = node.nodeValue || "";
    re.lastIndex = 0;
    if (!re.test(text)) return;
    re.lastIndex = 0;
    const frag = document.createDocumentFragment();
    let last = 0;
    let m;
    while ((m = re.exec(text))) {
      if (m.index > last) frag.appendChild(document.createTextNode(text.slice(last, m.index)));
      const line = Number(m[2]);
      const end = m[3] ? Number(m[3]) : line;
      frag.appendChild(fileButton(m[0].trim(), m[1], line, end));
      last = m.index + m[0].length;
    }
    if (last < text.length) frag.appendChild(document.createTextNode(text.slice(last)));
    node.replaceWith(frag);
  });
}

function locateFile(code, ann) {
  const inline = /^(.+?):(\\d+)(?:[-–—](\\d+))?$/.exec(code) || /^(.+?)#L(\\d+)(?:-L?(\\d+))?$/.exec(code);
  if (inline && isFilePath(inline[1])) {
    const line = Number(inline[2]);
    const end = inline[3] ? Number(inline[3]) : line;
    return { path: inline[1], line: line, end: end, label: inline[1] + ":" + line + (end !== line ? "-" + end : "") };
  }
  if (ann && isFilePath(code)) {
    const line = Number(ann[1]);
    const end = ann[2] ? Number(ann[2]) : line;
    return { path: code, line: line, end: end, label: code + " " + ann[0].trim() };
  }
  if (isFilePath(code)) return { path: code, line: 1, end: 1, label: code };
  return null;
}

function fileButton(label, file, line, end) {
  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "file-link";
  btn.textContent = label;
  btn.dataset.path = file;
  btn.dataset.line = String(line || 1);
  btn.dataset.end = String(end || line || 1);
  btn.title = "Open " + file;
  return btn;
}

function appendInline(parent, text) {
  const re = /(\`+)([^\`]*)\\1|\\*\\*([^*]+)\\*\\*|\\*([^*]+)\\*/g;
  let last = 0;
  let m;
  while ((m = re.exec(text))) {
    if (m.index > last) parent.appendChild(document.createTextNode(text.slice(last, m.index)));
    if (m[1]) {
      const after = text.slice(re.lastIndex);
      const ann = /^\\s*\\((?:around\\s+)?lines?\\s+(\\d+)(?:\\s*[-–—]\\s*(\\d+))?\\)/.exec(after);
      const loc = locateFile(m[2], ann);
      if (loc) {
        parent.appendChild(fileButton(loc.label, loc.path, loc.line, loc.end));
        if (ann) re.lastIndex += ann[0].length;
      } else {
        const codeEl = document.createElement("code");
        codeEl.textContent = m[2];
        parent.appendChild(codeEl);
      }
    } else if (m[3] !== undefined) {
      const strong = document.createElement("strong");
      strong.textContent = m[3];
      parent.appendChild(strong);
    } else if (m[4] !== undefined) {
      const em = document.createElement("em");
      em.textContent = m[4];
      parent.appendChild(em);
    }
    last = re.lastIndex;
  }
  if (last < text.length) parent.appendChild(document.createTextNode(text.slice(last)));
  linkPlainRefs(parent);
}

function isTableSep(line) {
  const s = line.trim();
  if (s.indexOf("|") < 0 || s.indexOf("-") < 0) return false;
  return /^\\|?\\s*:?-{3,}:?\\s*(\\|\\s*:?-{3,}:?\\s*)+\\|?$/.test(s);
}

function isTableRow(line) {
  return line.indexOf("|") >= 0 && !isTableSep(line);
}

function tableAt(lines, i) {
  return i + 1 < lines.length && isTableRow(lines[i]) && isTableSep(lines[i + 1]);
}

function splitCells(line) {
  let s = line.trim();
  if (s.charAt(0) === "|") s = s.slice(1);
  if (s.charAt(s.length - 1) === "|") s = s.slice(0, -1);
  return s.split("|").map((cell) => cell.trim());
}

function columnAlign(sep) {
  return splitCells(sep).map((cell) => {
    const t = cell.trim();
    const left = t.charAt(0) === ":";
    const right = t.charAt(t.length - 1) === ":";
    if (left && right) return "center";
    if (right) return "right";
    return "";
  });
}

function appendBlocks(root, text) {
  const lines = text.split("\\n");
  let i = 0;
  while (i < lines.length) {
    if (!lines[i].trim()) { i++; continue; }
    if (tableAt(lines, i)) {
      const align = columnAlign(lines[i + 1]);
      const wrap = document.createElement("div");
      wrap.className = "md-table";
      const table = document.createElement("table");
      const thead = document.createElement("thead");
      const headRow = document.createElement("tr");
      splitCells(lines[i]).forEach((cell, col) => {
        const th = document.createElement("th");
        if (align[col]) th.style.textAlign = align[col];
        appendInline(th, cell);
        headRow.appendChild(th);
      });
      thead.appendChild(headRow);
      table.appendChild(thead);
      i += 2;
      const tbody = document.createElement("tbody");
      while (i < lines.length && lines[i].trim() && isTableRow(lines[i])) {
        const tr = document.createElement("tr");
        splitCells(lines[i]).forEach((cell, col) => {
          const td = document.createElement("td");
          if (align[col]) td.style.textAlign = align[col];
          appendInline(td, cell);
          tr.appendChild(td);
        });
        tbody.appendChild(tr);
        i++;
      }
      table.appendChild(tbody);
      wrap.appendChild(table);
      root.appendChild(wrap);
      continue;
    }
    if (/^#{1,3}\\s+/.test(lines[i])) {
      const h = document.createElement("p");
      h.className = "md-h";
      appendInline(h, lines[i].replace(/^#{1,3}\\s+/, ""));
      root.appendChild(h);
      i++;
      continue;
    }
    if (/^\\s*[-*]\\s+/.test(lines[i])) {
      const ul = document.createElement("ul");
      while (i < lines.length && /^\\s*[-*]\\s+/.test(lines[i])) {
        const li = document.createElement("li");
        appendInline(li, lines[i].replace(/^\\s*[-*]\\s+/, ""));
        ul.appendChild(li);
        i++;
      }
      root.appendChild(ul);
      continue;
    }
    if (/^\\s*\\d+[.)]\\s+/.test(lines[i])) {
      const ol = document.createElement("ol");
      while (i < lines.length && /^\\s*\\d+[.)]\\s+/.test(lines[i])) {
        const li = document.createElement("li");
        appendInline(li, lines[i].replace(/^\\s*\\d+[.)]\\s+/, ""));
        ol.appendChild(li);
        i++;
      }
      root.appendChild(ol);
      continue;
    }
    const buf = [];
    while (i < lines.length && lines[i].trim() && !tableAt(lines, i) && !/^\\s*[-*]\\s+/.test(lines[i]) && !/^\\s*\\d+[.)]\\s+/.test(lines[i]) && !/^#{1,3}\\s+/.test(lines[i])) {
      buf.push(lines[i]);
      i++;
    }
    const p = document.createElement("p");
    buf.forEach((line, idx) => {
      if (idx) p.appendChild(document.createElement("br"));
      appendInline(p, line);
    });
    root.appendChild(p);
  }
}

function splitFences(src) {
  const out = [];
  let rest = String(src || "");
  while (rest) {
    const open = rest.indexOf("\`\`\`");
    if (open < 0) {
      out.push({ text: rest });
      break;
    }
    if (open > 0) out.push({ text: rest.slice(0, open) });
    const nl = rest.indexOf("\\n", open);
    const start = nl < 0 ? rest.length : nl + 1;
    const close = rest.indexOf("\`\`\`", start);
    if (close < 0) {
      out.push({ code: true, text: rest.slice(start) });
      break;
    }
    out.push({ code: true, text: rest.slice(start, close) });
    rest = rest.slice(close + 3);
    if (rest.charAt(0) === "\\n") rest = rest.slice(1);
  }
  return out;
}

function paintMarkdown(el, text) {
  el.replaceChildren();
  for (const block of splitFences(text)) {
    if (block.code) {
      const pre = document.createElement("pre");
      const code = document.createElement("code");
      code.textContent = block.text.replace(/\\n$/, "");
      pre.appendChild(code);
      el.appendChild(pre);
      continue;
    }
    appendBlocks(el, block.text);
  }
}

function add(className, text) {
  const el = document.createElement("div");
  el.className = "msg " + className;
  if (className === "assistant") {
    el.dataset.raw = text || "";
    paintMarkdown(el, el.dataset.raw);
  } else {
    el.textContent = text;
  }
  log.appendChild(el);
  scheduleScroll();
  return el;
}

function clipTool(text) {
  const body = String(text || "");
  return body.length > 2000 ? body.slice(0, 2000) + "…" : body;
}

function addTool(name) {
  const el = document.createElement("div");
  el.className = "msg tool";
  const head = document.createElement("div");
  head.className = "tool-head";
  head.textContent = name || "tool";
  const body = document.createElement("pre");
  body.className = "tool-body";
  el.append(head, body);
  log.appendChild(el);
  scheduleScroll();
  refreshToolToggle();
  return el;
}

function setToolResult(el, text, success) {
  const head = el.querySelector(".tool-head");
  const body = el.querySelector(".tool-body");
  if (!success) {
    el.classList.add("failed");
    if (head && !head.textContent.endsWith(" failed")) head.textContent += " failed";
  }
  if (body) body.textContent = clipTool(text);
  scheduleScroll();
}

function refreshToolToggle() {
  const count = log.querySelectorAll(".tool").length;
  toolToggle.hidden = count === 0;
  toolToggle.textContent = toolsCollapsed ? "Show tools" : "Hide tools";
  document.body.classList.toggle("tools-collapsed", toolsCollapsed);
}

function renderHistory(entries, rewind) {
  // A full history frame follows clear_chat. Replacing the log is the clear.
  // Unanswered sends go with the old transcript. The queue rows stay:
  // session_state, which carries the queue, arrives before this frame.
  log.replaceChildren();
  live = null;
  pending.reset();
  paintQueue();
  const cards = new Map();
  const first = (entries || []).find((entry) => entry.role === "user" && entry.content);
  if (first) setChatTitle(first.content);
  for (const entry of entries || []) {
    if (entry.role === "user") {
      if (entry.content) add("user", entry.content);
      continue;
    }
    if (entry.role === "assistant") {
      if (entry.reasoning) add("thinking", entry.reasoning);
      if (entry.content) add("assistant", entry.content);
      for (const call of entry.toolCalls || []) {
        const card = addTool(call.name || "tool");
        if (call.id) cards.set(call.id, card);
      }
      continue;
    }
    if (entry.role === "tool") {
      const card = (entry.toolCallId && cards.get(entry.toolCallId)) || addTool("tool");
      setToolResult(card, entry.content || "", true);
    }
  }
  if (rewind && turnActive) {
    const box = ensureLive();
    if (rewind.thinking) box.thinking = add("thinking", rewind.thinking);
    if (rewind.content) box.answer = add("assistant", rewind.content);
    box.thinkingPos = rewind.thinkingPos || 0;
    box.contentPos = rewind.contentPos || 0;
  }
  refreshToolToggle();
}

// The server reports cumulative UTF-16 offsets in this round. A frame
// queued behind the attach snapshot may overlap its final characters.
function streamDelta(box, key, msg) {
  const pos = box[key] || 0;
  if (!pos || !msg.pos) return msg.text;
  if (msg.pos <= pos) return "";
  box[key] = 0;
  return msg.text.slice(Math.max(0, pos + msg.text.length - msg.pos));
}

function ensureLive() {
  if (!live) {
    live = { thinking: null, answer: null, tool: null };
  }
  return live;
}

let setupProviders = [];
let setupModel = "";
let setupMcp = "";
let setupKnown = false;
let setupPending = "";

function setupStep() {
  if (!setupKnown) {
    return "";
  }
  const endpoint = setupProviders.some((p) => p && p.baseUrl);
  if (!endpoint) {
    return "endpoint";
  }
  if (!setupModel) {
    return "model";
  }
  if (String(setupMcp || "").toLowerCase() !== "on") {
    return "mcp";
  }
  return "";
}

function fillSetupModels() {
  const sel = document.getElementById("setup-models");
  const typed = document.getElementById("setup-model-typed");
  const has = catalog.length > 0;
  sel.hidden = !has;
  typed.hidden = has;
  if (!has) {
    return;
  }
  const current = sel.value;
  sel.replaceChildren();
  for (const model of catalog) {
    const provider = model.provider || "default";
    const opt = document.createElement("option");
    opt.value = provider + "\t" + model.id;
    opt.textContent = provider !== "default" ? provider + " · " + model.id : model.id;
    sel.appendChild(opt);
  }
  if (current && Array.from(sel.options).some((opt) => opt.value === current)) {
    sel.value = current;
  }
}

function paintSetup() {
  const step = setupStep();
  document.getElementById("setup").hidden = !step;
  const order = { endpoint: 0, model: 1, mcp: 2 };
  for (const name of ["endpoint", "model", "mcp"]) {
    const mark = document.getElementById("setup-mark-" + name);
    const panel = document.getElementById("setup-" + name);
    mark.className = step && order[name] < order[step] ? "done" : name === step ? "now" : "";
    panel.hidden = name !== step;
  }
  if (step === "model") {
    fillSetupModels();
  }
  if (step === "mcp") {
    const button = document.getElementById("setup-mcp-on");
    button.disabled = false;
    button.textContent = "Turn on MCP";
  }
}

function setMenu(open) {
  menu.hidden = !open;
  menuBtn.setAttribute("aria-expanded", open ? "true" : "false");
}

const pathAsk = document.getElementById("path-ask");
let pathAskID = null;

function showPathAsk(msg) {
  pathAskID = msg.id;
  document.getElementById("path-ask-file").textContent = msg.path || "";
  pathAsk.hidden = false;
  document.getElementById("path-deny").focus();
}

function hidePathAsk(id) {
  if (id !== undefined && id !== null && id !== pathAskID) {
    return;
  }
  pathAsk.hidden = true;
  pathAskID = null;
}

function answerPath(allow) {
  const id = pathAskID;
  if (id === null) {
    return;
  }
  hidePathAsk(id);
  vscodeApi.postMessage({ type: "pathAnswer", id, allow });
}

window.addEventListener("message", (event) => {
  const msg = event.data || {};
  if (msg.type === "pathApproval") {
    if (msg.hide) {
      hidePathAsk(msg.id);
    } else {
      showPathAsk(msg);
    }
    return;
  }
  if (msg.type === "restoreInput") {
    // The send never reached gogen: the drawn copy goes, the draft comes back.
    if (msg.chatId && msg.chatId !== chatId) {
      const draft = drafts.get(msg.chatId);
      drafts.set(msg.chatId, draft ? msg.text + "\\n\\n" + draft : msg.text);
      return;
    }
    if (msg.queueId) unsend(msg.queueId);
    restoreDraft(msg.text);
    paintQueue();
    return;
  }
  if (msg.type === "status") {
    setStatus(msg.state, msg.text);
    return;
  }
  if (msg.type === "chat") {
    changeChat(msg.id);
    return;
  }
  if (msg.type === "switching") {
    switching = msg.active;
    if (switching) closeHistory();
    refreshSend();
    paintChats();
    if (!switching && pathAsk.hidden) input.focus();
    return;
  }
  if (msg.type === "showHistory") {
    showHistory();
    return;
  }
  if (msg.type === "chats") {
    clearTimeout(historyTimer);
    historyLoading = false;
    chats = msg.items;
    paintChats();
    return;
  }
  if (msg.type === "workspace") {
    const folderBtn = document.getElementById("workspace");
    folderBtn.textContent = msg.label || "Folder";
    folderBtn.title = msg.folder || "";
    return;
  }
  if (msg.type === "config" || msg.type === "models") {
    if (msg.type === "models" && Array.isArray(msg.models)) catalog = msg.models;
    if (msg.type === "config") {
      setModel(msg.modelLabel, msg.model, msg.modelProvider);
      if (msg.sessionLabel) setChatTitle(msg.sessionLabel);
      if (typeof msg.codeIndexPhase === "string") {
        setIndexSpin(msg.codeIndexPhase, msg.codeIndexLine || "");
      }
      setupKnown = true;
      if (Array.isArray(msg.providers)) setupProviders = msg.providers;
      setupModel = msg.model || "";
      setupMcp = msg.mcp || "";
      if (msg.mode) setModeLabel(msg.mode);
      if (msg.mode || msg.model || msg.thinkingLevel || msg.reasoningEfforts || msg.reasoningEffortsUnsupported) {
        setThink(msg.thinkingLevel || "off", msg.reasoningEfforts, !!msg.reasoningEffortsUnsupported);
      }
      const note = document.getElementById("setup-note");
      if (setupPending && setupStep() === setupPending) {
        note.textContent = setupPending === "endpoint"
          ? "The endpoint was not saved. Check the URL."
          : "The model was not saved.";
      } else if (setupPending) {
        setupPending = "";
        note.textContent = "";
      }
    }
    paintContext();
    paintSetup();
    return;
  }
  if (msg.type === "context") {
    if (msg.sessionLabel) setChatTitle(msg.sessionLabel);
    contextData = msg;
    paintContext();
    return;
  }
  if (msg.type === "condensed") {
    if (msg.text && msg.text !== lastCondensed) {
      lastCondensed = msg.text;
      condensedEl.querySelector("span").textContent = msg.text;
      condensedEl.hidden = false;
    }
    return;
  }
  if (msg.type === "stats") {
    setRate(msg.tokensPerSec);
    return;
  }
  if (msg.type === "turn") {
    setTurn(msg.active);
    setRate(msg.tokensPerSec);
    return;
  }
  if (msg.type === "history") {
    renderHistory(msg.entries, msg.rewind);
    return;
  }
  if (msg.type === "queue") {
    applyQueue(msg.items, msg.left, msg.text);
    return;
  }
  if (msg.type === "userAcked") {
    takePendingSend();
    return;
  }
  if (msg.type === "thinking") {
    setTurn(true);
    const box = ensureLive();
    const text = streamDelta(box, "thinkingPos", msg);
    if (!text) return;
    // A tool call closed the previous bubble. This stretch is a new one,
    // placed under that call. Switching to an answer does the same.
    if (!box.thinking) {
      box.answer = null;
      box.thinking = add("thinking", "");
    }
    box.thinking.textContent += text;
    scheduleScroll();
    return;
  }
  if (msg.type === "token") {
    setTurn(true);
    const box = ensureLive();
    const text = streamDelta(box, "contentPos", msg);
    if (!text) return;
    if (!box.answer) {
      box.thinking = null;
      box.answer = add("assistant", "");
    }
    const answer = box.answer;
    answer.dataset.raw = (answer.dataset.raw || "") + text;
    if (!answer._paint) {
      answer._paint = requestAnimationFrame(() => {
        answer._paint = 0;
        paintMarkdown(answer, answer.dataset.raw || "");
        scheduleScroll();
      });
    }
    return;
  }
  if (msg.type === "codeIndex") {
    setIndexSpin(msg.phase, msg.line);
    if (live && live.tool) {
      const head = live.tool.querySelector(".tool-head");
      const body = live.tool.querySelector(".tool-body");
      if (head && body && head.textContent === "search_meaning" && msg.line) {
        body.textContent = msg.line;
      }
    }
    return;
  }
  if (msg.type === "tool") {
    setTurn(true);
    const box = ensureLive();
    box.contentPos = box.thinkingPos = 0;
    box.thinking = null;
    box.answer = null;
    box.tool = addTool(msg.name);
    return;
  }
  if (msg.type === "toolResult") {
    const box = ensureLive();
    const target = box.tool || addTool(msg.name);
    setToolResult(target, msg.text, msg.success !== false);
    box.tool = null;
    return;
  }
  if (msg.type === "notice") {
    if (msg.kind === "sessions") closeHistory();
    if (msg.reply) settleReply(msg.queueId, msg.text);
    if (msg.text) add("notice", msg.text);
    // A refused Send now: repainting gives the button back.
    if (msg.kind === "queue") paintQueue();
    return;
  }
  if (msg.type === "turnEnd") {
    live = null;
    lastCondensed = "";
  }
});

toolToggle.addEventListener("click", () => {
  toolsCollapsed = !toolsCollapsed;
  vscodeApi.setState(Object.assign({}, vscodeApi.getState(), { toolsCollapsed }));
  refreshToolToggle();
});
refreshToolToggle();
modelBtn.addEventListener("click", () => vscodeApi.postMessage({ type: "pickModel" }));
modeBtn.addEventListener("click", () => vscodeApi.postMessage({ type: "setMode", mode: currentMode === "plan" ? "act" : "plan" }));
thinkBtn.addEventListener("click", () => vscodeApi.postMessage({ type: "pickThinking" }));
cancelBtn.addEventListener("click", () => vscodeApi.postMessage({ type: "cancel" }));
document.getElementById("compact").addEventListener("click", () => vscodeApi.postMessage({ type: "compact" }));
document.getElementById("dismiss").addEventListener("click", () => { condensedEl.hidden = true; });
document.getElementById("settings").addEventListener("click", () => vscodeApi.postMessage({ type: "openSettings" }));
document.getElementById("board").addEventListener("click", () => vscodeApi.postMessage({ type: "openBoard" }));
document.getElementById("workspace").addEventListener("click", () => vscodeApi.postMessage({ type: "openWorkspace" }));
document.getElementById("setup-save-endpoint").addEventListener("click", () => {
  const baseUrl = document.getElementById("setup-url").value.trim();
  const note = document.getElementById("setup-note");
  if (!baseUrl) {
    note.textContent = "A base URL is required.";
    return;
  }
  setupPending = "endpoint";
  note.textContent = "Saving…";
  vscodeApi.postMessage({ type: "setupEndpoint", baseUrl, apiKey: document.getElementById("setup-key").value });
});
document.getElementById("setup-save-model").addEventListener("click", () => {
  const note = document.getElementById("setup-note");
  if (catalog.length) {
    const value = document.getElementById("setup-models").value || "";
    const split = value.indexOf("\t");
    if (split < 0) {
      note.textContent = "Choose a model.";
      return;
    }
    setupPending = "model";
    note.textContent = "Saving…";
    vscodeApi.postMessage({ type: "setupModel", provider: value.slice(0, split), id: value.slice(split + 1) });
    return;
  }
  const id = document.getElementById("setup-model-id").value.trim();
  if (!id) {
    note.textContent = "A model id is required.";
    return;
  }
  setupPending = "model";
  note.textContent = "Saving…";
  vscodeApi.postMessage({ type: "setupModel", provider: "default", id });
});
document.getElementById("setup-mcp-on").addEventListener("click", () => {
  const button = document.getElementById("setup-mcp-on");
  button.disabled = true;
  button.textContent = "Restarting…";
  document.getElementById("setup-note").textContent = "Turning MCP on and restarting gogen.";
  vscodeApi.postMessage({ type: "setupMcp" });
});
newChatBtn.addEventListener("click", () => chatAction("newChat"));
historyBtn.addEventListener("click", (event) => {
  event.stopPropagation();
  if (historyPanel.hidden) chatAction("chatHistory");
  else closeHistory();
});
document.getElementById("history-new").addEventListener("click", () => chatAction("newChat"));
historyPanel.addEventListener("click", (event) => event.stopPropagation());
historySearch.addEventListener("input", paintChats);
historyPanel.addEventListener("keydown", (event) => {
  const rows = Array.from(historyList.querySelectorAll("button"));
  if (event.key === "Enter" && event.target === historySearch) {
    event.preventDefault();
    if (rows.length) rows[0].click();
  } else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
    event.preventDefault();
    const next = rows.indexOf(event.target) + (event.key === "ArrowDown" ? 1 : -1);
    (rows[next] || historySearch).focus();
  }
});
menuBtn.addEventListener("click", (event) => {
  event.stopPropagation();
  closeHistory();
  setMenu(menu.hidden);
});
document.addEventListener("click", () => {
  setMenu(false);
  closeHistory();
});
document.getElementById("form").addEventListener("submit", (event) => {
  event.preventDefault();
  const text = input.value.trim();
  if (!text || switching) return;
  // Typed session commands sent as ordinary messages can interrupt the
  // running turn. Use the same non-cancelling operations as navigation.
  const command = /^\\/?(new|sessions|resume|fork)(?: +(.+))?$/i.exec(text);
  const name = command?.[1].toLowerCase();
  const arg = command?.[2] || "";
  if (name === "new" || name === "sessions" || (name === "resume" && /^\\S+$/.test(arg) && arg !== "del")) {
    input.value = "";
    fitInput();
    if (name === "resume") chatAction("openChat", arg);
    else chatAction(name === "new" ? "newChat" : "chatHistory");
    return;
  }
  if (name === "fork") {
    const index = !arg || arg === "last" ? -1 : /^\\d+$/.test(arg) ? Number(arg) : NaN;
    if (Number.isSafeInteger(index)) {
      input.value = "";
      fitInput();
      chatAction("forkChat", index);
      return;
    }
    // The dedicated fork operation only accepts an index or "last".
    if (turnActive) {
      add("notice", "Wait for this turn to finish before using that fork selector.");
      return;
    }
  }
  if (send.disabled) return;
  if (!log.querySelector(".user") && !text.startsWith("/")) setChatTitle(text);
  const id = newQueueId();
  pending.add(id, text);
  if (turnActive) {
    paintQueue();
  } else {
    // The server may still be in the turn when this view thinks it is idle.
    // The bubble is tagged so a queue frame can lift it back out of the
    // transcript instead of leaving a copy that scrolls away.
    live = null;
    const el = add("user", text);
    el.dataset.qid = id;
  }
  vscodeApi.postMessage({ type: "send", text, queueId: id, chatId });
  input.value = "";
  fitInput();
});

// newQueueId need not match the web client's ids. Both only have to pass the
// server's queue-id rule, which queueId.js and its test pin.
function newQueueId() {
  const bytes = new Uint8Array(8);
  crypto.getRandomValues(bytes);
  let hex = "";
  for (const b of bytes) hex += b.toString(16).padStart(2, "0");
  return "q-" + hex;
}

// paintQueue pins the server's queue, then the sends gogen has not answered
// yet. A pending send drawn in the transcript (sent while idle) is not pinned.
function paintQueue() {
  queueEl.replaceChildren();
  const shown = serverQueue.slice();
  for (const it of pending.list()) {
    if (!logBubble(it.id)) shown.push(it);
  }
  shown.forEach((it, i) => {
    const row = document.createElement("div");
    row.className = "msg user queued";
    const body = document.createElement("div");
    body.textContent = it.text;
    const actions = document.createElement("div");
    actions.className = "queue-actions";
    if (i === shown.length - 1) {
      const now = document.createElement("button");
      now.type = "button";
      now.textContent = "Send now";
      now.addEventListener("click", () => {
        now.disabled = true;
        now.textContent = "Sending…";
        vscodeApi.postMessage({ type: "queueSendNow", id: it.id });
      });
      actions.append(now);
    }
    const remove = document.createElement("button");
    remove.type = "button";
    remove.textContent = "Remove";
    remove.addEventListener("click", () => {
      vscodeApi.postMessage({ type: "queueRemove", id: it.id });
    });
    actions.append(remove);
    row.append(body, actions);
    queueEl.append(row);
  });
}

function logBubble(id) {
  return log.querySelector('.user[data-qid="' + CSS.escape(id) + '"]');
}

// unsend forgets a send and removes its early copy from the transcript.
function unsend(id) {
  pending.drop(id);
  const premature = logBubble(id);
  if (premature) premature.remove();
}

// restoreDraft puts the text of a send that did not run back into the
// composer, ahead of anything typed since.
function restoreDraft(text) {
  if (!text) return;
  input.value = input.value ? text + "\\n\\n" + input.value : text;
  fitInput();
}

// drawSent shows a send that ran, unless it is already in the transcript.
function drawSent(id, text) {
  if (logBubble(id)) return;
  live = null;
  const el = add("user", text);
  el.dataset.qid = id;
}

// applyQueue takes the server's queue. left lists the ids whose turn just
// started, and text is the one message that turn runs. The queue rows show
// queued sends, and the started turn is drawn once, so the early copies go.
function applyQueue(items, left, text) {
  const next = [];
  for (const it of items || []) {
    if (it && typeof it.id === "string" && typeof it.text === "string") next.push(it);
  }
  pending.queue(next, left);
  for (const it of next) unsend(it.id);
  if (left && left.length) {
    left.forEach(unsend);
    live = null;
    add("user", text);
  }
  serverQueue = next;
  paintQueue();
}

// takePendingSend handles user_acked.
function takePendingSend() {
  const sent = pending.acked();
  if (sent) drawSent(sent.id, sent.text);
  paintQueue();
}

// settleReply handles a response. A send that did not run goes back into the
// composer. Any other answered send was a command gogen handled without a
// turn.
function settleReply(queueId, text) {
  const sent = pending.replied(queueId, text, turnActive);
  if (!sent) return;
  if (sent.failed) {
    unsend(sent.id);
    restoreDraft(sent.text);
  } else {
    drawSent(sent.id, sent.text);
  }
  paintQueue();
}
window.addEventListener("message", (event) => {
  const msg = event.data || {};
  if (msg.type !== "copySelection") return;
  let text = "";
  if (document.activeElement === input) {
    const start = input.selectionStart;
    const end = input.selectionEnd;
    if (start !== end) text = input.value.slice(start, end);
  }
  if (!text) {
    const sel = window.getSelection();
    if (sel && !sel.isCollapsed) text = sel.toString();
  }
  if (text) vscodeApi.postMessage({ type: "copiedText", text });
});
document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape" || event.repeat) return;
  if (!pathAsk.hidden) return;
  if (!historyPanel.hidden) {
    event.preventDefault();
    closeHistory();
    historyBtn.focus();
    return;
  }
  if (!menu.hidden) {
    setMenu(false);
    event.preventDefault();
    return;
  }
  if (!turnActive || switching) return;
  event.preventDefault();
  vscodeApi.postMessage({ type: "cancel" });
});
log.addEventListener("click", (event) => {
  const btn = event.target && event.target.closest ? event.target.closest(".file-link") : null;
  if (!btn) return;
  vscodeApi.postMessage({
    type: "openFile",
    path: btn.dataset.path,
    line: Number(btn.dataset.line) || 1,
    end: Number(btn.dataset.end) || Number(btn.dataset.line) || 1,
  });
});
input.addEventListener("input", fitInput);
input.addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !event.shiftKey) {
    event.preventDefault();
    document.getElementById("form").requestSubmit();
  }
});
document.getElementById("path-allow").addEventListener("click", () => answerPath(true));
document.getElementById("path-deny").addEventListener("click", () => answerPath(false));
pathAsk.addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    event.preventDefault();
    event.stopPropagation();
    answerPath(false);
  }
});
vscodeApi.postMessage({ type: "ready" });
</script>
</body>
</html>`;
}

module.exports = { ChatViewProvider };
