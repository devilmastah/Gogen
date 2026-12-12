'use strict';
// Regression: an identical board_state broadcast must not wipe the columns
// and rebuild every card. The server re-broadcasts a fresh snapshot on every
// mutation — including frames whose content is identical to what the DOM
// already shows — and the rebuild would close an open start-popover or
// tap-to-move mode mid-interaction. handleBoardState now skips the rebuild
// when the JSON signature is unchanged; this test drives the identical
// broadcast through the real web UI and checks the DOM identity survives.
// Run: node scripts/test_board_skip_identical.js
const fs = require('fs');
const path = require('path');
const { JSDOM } = require(require('node:path').join(__dirname, '..', 'tmp', 'gogen-jsdom', 'node_modules', 'jsdom'));
const { loadAppJs, installEditorStubs } = require('./web-harness');

const ROOT = path.join(__dirname, '..');

async function main() {
  const html = fs.readFileSync(path.join(ROOT, 'internal/server/web/index.html'), 'utf8');
  const dom = new JSDOM(html, { url: 'http://localhost/', runScripts: 'dangerously', pretendToBeVisual: true });
  const { window } = dom;
  const { document } = window;

  window.matchMedia = window.matchMedia || (() => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  window.HTMLElement.prototype.scrollIntoView = function () {};
  window.Notification = { permission: 'denied', requestPermission: () => Promise.resolve('denied') };
  window.navigator.clipboard = { writeText: async () => {} };
  window.Terminal = class {
    constructor() { this._cbs = {}; }
    open() {} write() {} fit() {}
    onData(cb) { this._cbs.data = cb; }
    onResize() { return { dispose() {} }; }
    dispose() {} reset() {} focus() {}
  };
  window.FitAddon = class { fit() {} };

  const sockets = [];
  class FakeWS {
    constructor() { this.readyState = 0; this.sent = []; sockets.push(this); }
    static OPEN = 1;
    static CONNECTING = 0;
    send(msg) { this.sent.push(JSON.parse(msg)); }
    close() { this.readyState = 3; }
  }
  window.WebSocket = FakeWS;

  installEditorStubs(window);
  window.marked = { use() {}, parse(text) { return String(text == null ? '' : text); } };
  window.DOMPurify = { sanitize: (raw) => raw };

  loadAppJs(window);

  const ws = sockets[0];
  if (!ws) throw new Error('app.js did not construct a WebSocket');
  window.addEventListener('error', (e) => { console.error('WINDOW ERROR:', e.error && e.error.stack || e.message); });
  const recv = (obj) => {
    ws.onmessage({ data: JSON.stringify(obj) });
  };
  const evalJs = (code) => window.eval(code);
  const colsDiv = () => document.getElementById('board-columns');
  const cardCount = () => colsDiv().querySelectorAll('.board-card').length;
  const boardActive = () => document.getElementById('board-pane').classList.contains('active');
  const boardState = (n, status) => ({
    type: 'board_state',
    boardState: {
      columns: ['backlog', 'ready', 'in_progress', 'in_review', 'blocked', 'done'],
      items: Array.from({ length: n }, (_, i) => ({
        id: String(i + 1),
        title: `Ticket ${i + 1}`,
        status: status || 'backlog',
      })),
    },
  });

  let failures = 0;
  const check = (desc, ok) => {
    console.log(`${ok ? 'PASS' : 'FAIL'}: ${desc}`);
    if (!ok) failures++;
  };

  // 1. Connect + enable the board feature, switch to the board pane.
  ws.readyState = FakeWS.OPEN;
  ws.onopen();
  window.applyServerConfig({
    board: 'on', subagent: 'off', subagentMaxDepth: 1,
    subagentModel: '', subagentThinkingLevel: '',
    reasoningEfforts: [], model: 'm1',
  });
  evalJs("switchMainPane('board')");
  check('board pane active after switch', boardActive());

  // 2. Broadcast the first state: the pane rebuilds (1 card).
  recv(boardState(1));
  check('visible board: first broadcast rebuilds', cardCount() === 1);
  const firstColumn = colsDiv().querySelector('.board-column');
  const firstCard = colsDiv().querySelector('.board-card');
  check('card exists after the first broadcast', !!firstCard);
  const firstCardElement = firstCard;

  // 3. Broadcast the IDENTICAL state: the DOM must not be touched.
  recv(boardState(1));
  check('identical broadcast does not rebuild (same card node)',
    colsDiv().querySelector('.board-card') === firstCardElement);
  check('identical broadcast keeps the card count', cardCount() === 1);

  // 4. Broadcast a DIFFERENT state: the rebuild must happen.
  recv(boardState(2));
  check('changed broadcast rebuilds (2 cards)', cardCount() === 2);
  check('changed broadcast replaced the card node', colsDiv().querySelector('.board-card') !== firstCardElement);

  if (failures === 0) {
    console.log('\nAll board skip-identical checks passed.');
    process.exit(0);
  }
  console.error(`\n${failures} check(s) failed.`);
  process.exit(1);
}

main().catch((e) => { console.error(e); process.exit(1); });
