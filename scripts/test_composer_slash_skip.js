'use strict';
// Regression: the slash suggest box rebuilt its whole list (wipe + recreate
// every row + every listener) on every keystroke — even when the value
// changed nothing visible. Now updateSlashSuggest skips the rebuild when
// the list is identical to what is already rendered. This test drives the
// REAL composer through the jsdom harness and asserts the DOM survives an
// unchanged value.
// Run: node scripts/test_composer_slash_skip.js
const fs = require('fs');
const path = require('path');
const { JSDOM } = require(require('node:path').join(__dirname, '..', 'tmp', 'gogen-jsdom', 'node_modules', 'jsdom'));
const { loadAppJs, installEditorStubs } = require('./web-harness');

const ROOT = path.join(__dirname, '..');

function boot() {
  const html = fs.readFileSync(path.join(ROOT, 'internal/server/web/index.html'), 'utf8');
  const dom = new JSDOM(html, { url: 'http://localhost/', runScripts: 'dangerously', pretendToBeVisual: true });
  const { window } = dom;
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
  window.localStorage.setItem('gogen_notifications', 'off');
  loadAppJs(window);
  const ws = sockets[0];
  if (!ws) throw new Error('app.js did not construct a WebSocket');
  ws.readyState = FakeWS.OPEN;
  ws.onopen();
  return { window, ws };
}

async function main() {
  const { window } = boot();
  const { document } = window;
  const input = document.getElementById('message-input');
  const box = document.getElementById('slash-suggest');

  let failures = 0;
  const check = (desc, ok) => {
    console.log(`${ok ? 'PASS' : 'FAIL'}: ${desc}`);
    if (!ok) failures++;
  };

  const typeValue = (text) => {
    input.value = text;
    input.dispatchEvent(new window.Event('input', { bubbles: true }));
  };

  // 1. '/h' opens the box, one row, first row active (index resets on input).
  typeValue('/h');
  const firstRow = box.querySelector('.slash-item');
  check('slash box opens for /h', box.classList.contains('open'));
  check('one suggestion row rendered', !!firstRow);
  check('first row is the active one', firstRow && firstRow.classList.contains('active'));
  const identity = box.firstChild;

  // 2. The same value again: the box must not rebuild (same nodes survive).
  typeValue('/h');
  check('unchanged value leaves the rendered box alive', box.firstChild === identity);
  check('unchanged value keeps the same suggestion node', box.querySelector('.slash-item') === firstRow);

  // 3. A changed value whose match list differs forces a rebuild.
  typeValue('/p');
  check('changed value rebuilds the row', box.querySelector('.slash-item') !== firstRow);
  check('changed value shows the new match', (box.textContent || '').includes('/plan'));

  // 4. A value with no match hides the box again.
  typeValue('/zzz');
  check('no match closes the box', !box.classList.contains('open'));

  // 5. Re-entering a valid list re-opens the box (fresh render).
  typeValue('/h');
  check('valid value re-opens the box', box.classList.contains('open'));
  check('re-opened box has a row', !!box.querySelector('.slash-item'));

  if (failures === 0) {
    console.log('\nAll slash-skip checks passed.');
    process.exit(0);
  }
  console.error(`\n${failures} check(s) failed.`);
  process.exit(1);
}

main().catch((e) => { console.error(e); process.exit(1); });
