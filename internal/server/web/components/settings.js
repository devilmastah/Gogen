// Settings modal + all persisted preferences for the GoGen web UI:
// the tabbed settings overlay (last-used tab persisted), the
// server-backed feature toggles (board / subagents), the runtime
// config options, the MCP test flow, the providers list, the theme
// (system-preference detection + override), file-click behavior,
// the chat diff viewer mode, the Monaco editor preferences,
// desktop notifications, the "show reply model" toggle and the
// accent color.
//
// Server-backed values round-trip over the chat WebSocket: app.js
// keeps the ws dispatch (config / test_mcp / provider_test) and
// forwards the payloads to applyFeatureSettings /
// applyRuntimeSettings / applyProviderSettings / applyMCPSettings
// below; the per-bubble reply-model render hook stays in app.js and
// reads the preference through getShowReplyModelPref.
//
// Wiring: app.js calls initSettings(deps) once at startup.
//   deps.getWs()                     — the chat WebSocket (or null)
//   deps.getPane()                   — the active pane
//   deps.getModels()                 — the available-models catalog
//   deps.requestModels()             — force a model-catalog refetch
//   deps.switchMainPane(pane)        — switch the main screen
//   deps.showToast(message, kind)    — the toast stack
//   deps.applyReplyModelChips()      — re-sync the per-bubble model chips
//   deps.setSubagentModel(v)         — the settings subagent picker state
//   deps.setSubagentThinkingLevel(v) — the settings subagent picker state
//   deps.renderSubagentPicker()      — re-render the settings subagent picker

import { openModal, closeModal, setMonacoTheme, applyEditorPrefs } from '/editor.js';
import { requestBoardState, setBoardStartPrompt } from '/components/board.js';
import { requestAutomationsState, automationsPaneVisible } from '/components/automations.js';
import { icon } from '/components/icons.js';
import { SETTINGS_SCHEMA } from '/components/settings-schema.js';
import { renderSettings } from '/components/settings-render.js';
// Safe localStorage access (see storage.js): several preferences below are
// read at module top level, where an unguarded access would throw in a
// storage-blocked browser and abort this module's (and app.js's) evaluation.
import { storageGet, storageSet, storageRemove } from '/components/storage.js';

// Build the modal body (sidebar + panels + rows) from the schema
// (components/settings-schema.js) before any control is looked up by id
// below.
renderSettings();

let deps = null;

export function initSettings(d) {
    deps = d;
}

// === Uncommitted-edit tracking (see holdsDraft) ===
// Lives here, above the control wiring, because the feature-select/number
// wiring below runs at module evaluation and needs trackDraft: a `const`
// declared next to its use further down would be in its temporal dead zone.
const draftControls = new WeakSet();

// Marks `el` as "being edited" on the first keystroke and clears it again when
// the edit is committed by `change` (blur or Enter — the same event that sends
// it to the server).
function trackDraft(el) {
    el.addEventListener('input', () => draftControls.add(el));
    el.addEventListener('change', () => draftControls.delete(el));
}

// True when a server push must NOT overwrite `el`. A config push lands on
// every attached client (another tab, another pane, a background agent, a
// feature toggle) and carries every runtime value, so syncing blindly threw
// away whatever was being typed at that moment.
//
// Only a control the user actually typed into and has not committed yet
// counts as a draft: a merely focused (or still unpopulated) field keeps
// syncing, so no value can be stranded. Skipping a draft loses nothing — the
// commit sends it and the echo that follows is what syncs the field.
function holdsDraft(el, serverValue) {
    if (!el || !draftControls.has(el)) return false;
    return String(el.value) !== String(serverValue);
}

// === Settings modal ===
const settingsBtn = document.getElementById('settings-btn');
const settingsOverlay = document.getElementById('settings-overlay');
const themeSelect = document.getElementById('theme-select');

// Settings sections are tabbed (sidebar): showSettingsTab reveals
// one .settings-group panel at a time. The last-used tab persists
// per browser (localStorage); opening the modal from a screen with
// a natural settings home (chat/editor/board) auto-selects that tab
// instead — the screen the user is on wins on open.
const SETTINGS_TAB_STORAGE = 'gogen-settings-tab';
const SCREEN_TO_SETTINGS_TAB = { chat: 'chat', editor: 'editor', board: 'board', automations: 'automations' };
let settingsTab = storageGet(SETTINGS_TAB_STORAGE) || 'chat';

export function showSettingsTab(tab) {
    const panel = document.getElementById('settings-tab-' + tab);
    if (!panel) tab = 'chat'; // stale localStorage value — fall back
    settingsTab = tab;
    storageSet(SETTINGS_TAB_STORAGE, tab);
    document.querySelectorAll('.settings-tab-btn').forEach((btn) => {
        const on = btn.dataset.tab === tab;
        btn.classList.toggle('active', on);
        btn.setAttribute('aria-selected', on ? 'true' : 'false');
    });
    document.querySelectorAll('.settings-group[role="tabpanel"]').forEach((p) => {
        p.hidden = p.id !== 'settings-tab-' + tab;
    });
}

export function openSettings() {
    const pane = document.querySelector('.main-tab.active')?.dataset.pane;
    showSettingsTab(SCREEN_TO_SETTINGS_TAB[pane] || settingsTab);
    openModal(settingsOverlay);
    // The subagent model picker (Agent tab) needs the model catalog;
    // fetch it on open — the reply refreshes the toolbar picker too
    // (shared list_models flow, server-cached).
    const ws = deps.getWs();
    if (document.getElementById('subagent-enabled-select')?.value === 'on'
        && ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: 'list_models' }));
    }
}

export function closeSettings() {
    closeModal(settingsOverlay);
}

export function isSettingsOpen() {
    return settingsOverlay.classList.contains('active');
}

settingsBtn.addEventListener('click', openSettings);
document.querySelector('.settings-sidebar')?.addEventListener('click', (e) => {
    const btn = e.target.closest('.settings-tab-btn');
    if (btn && btn.dataset.tab) showSettingsTab(btn.dataset.tab);
});
document.getElementById('settings-close-btn')?.addEventListener('click', () => {
    closeSettings();
});
settingsOverlay.addEventListener('click', (e) => {
    if (e.target === settingsOverlay) closeSettings();
});

// === Feature settings: server-backed toggles (config WS message) ===
// Unlike the localStorage preferences above, these round-trip to the
// server: the toggle applies live to every session and is persisted
// to .gogen/gogen.conf. The select state follows the config push
// (applyFeatureSettings), so multiple tabs stay in sync.
// Every `channel: 'feature'` SELECT is wired generically off its
// featureKey: a change sends that single field and the config push
// (applyFeatureSettings) syncs it back. The numeric feature rows
// (subagent depth/limit) are wired the same way, with their clamp bounds
// read from the control's own min/max (see FEATURE_NUMBERS below).
const FEATURE_SELECTS = SETTINGS_SCHEMA
    .filter((e) => e.channel === 'feature' && e.type === 'select')
    .map((e) => ({ id: e.id, featureKey: e.featureKey }));
for (const f of FEATURE_SELECTS) {
    const el = document.getElementById(f.id);
    if (!el) continue;
    el.addEventListener('change', () => sendFeatureConfig({ [f.featureKey]: el.value }));
}
const codeIndexReindex = document.getElementById('code-index-reindex');
if (codeIndexReindex) {
    codeIndexReindex.hidden = true;
    codeIndexReindex.addEventListener('click', () => {
        const ws = deps.getWs();
        if (!ws || ws.readyState !== WebSocket.OPEN) return;
        const pane = deps.getPane();
        ws.send(JSON.stringify({ type: 'reindex_code', sessionId: pane ? pane.id || '' : '' }));
    });
}
// Numeric feature rows are wired generically too, and their clamp bounds
// come from the control's own min/max — which the renderer took from the
// schema. A second copy of "10" / "32" here used to be the only
// enforcement of the documented maximum (the server rejects only
// negatives), so editing the schema would have left the clamp silently
// disagreeing with the control the user sees.
const FEATURE_NUMBERS = SETTINGS_SCHEMA
    .filter((e) => e.channel === 'feature' && e.type === 'number')
    .map((e) => ({ id: e.id, featureKey: e.featureKey }));
for (const f of FEATURE_NUMBERS) {
    const el = document.getElementById(f.id);
    if (!el) continue;
    trackDraft(el);
    el.addEventListener('change', () => {
        const min = el.min === '' ? 0 : Number(el.min);
        const max = el.max === '' ? Infinity : Number(el.max);
        const n = parseInt(el.value, 10);
        if (!Number.isFinite(n) || n < min) {
            // Out of range on the low side: restore the minimum, send nothing.
            el.value = String(min);
            return;
        }
        const clamped = Math.min(n, max);
        el.value = String(clamped);
        sendFeatureConfig({ [f.featureKey]: clamped });
    });
}

// ── Feature settings (board / subagents) ──
// Server-backed: the settings-modal controls and the board tab
// visibility follow the config push (data.board / data.subagent /
// data.subagentMaxDepth), so every tab stays in sync without
// localStorage. Toggling board off while the board pane is the
// active view falls back to chat; the board data is untouched.
// codeIndexSeen is the newest index sequence this page has shown.
// A config frame can carry an older snapshot than the progress frame
// that already arrived. The same rule is acceptCodeIndexSeq in the
// sidebar host.
let codeIndexSeen = 0;

// resetCodeIndexSeq forgets the last sequence. A reconnect starts a fresh
// server process (or a new index), whose sequence restarts at 1; without the
// reset every new frame would look older than the one already shown.
export function resetCodeIndexSeq() {
    codeIndexSeen = 0;
}

// applyCodeIndexFrame paints the settings line and the toolbar spinner
// when seq is newer than the line already shown. It returns false when
// the frame is older.
export function applyCodeIndexFrame(seq, phase, line) {
    const n = Number(seq) || 0;
    if (!n) {
        if (codeIndexSeen !== 0) return false;
    } else if (n <= codeIndexSeen) {
        return false;
    } else {
        codeIndexSeen = n;
    }
    const text = line || '';
    const note = document.getElementById('code-index-progress');
    if (note && text) note.textContent = text;
    const spin = document.getElementById('tb-index-spin');
    if (spin) {
        const updating = phase === 'walking' || phase === 'embedding' || phase === 'writing';
        spin.hidden = !updating;
        spin.title = updating && text ? text : 'Updating the code index';
    }
    return true;
}

export function applyFeatureSettings(data) {
    const boardOn = data.board === 'on';
    const subagentOn = data.subagent === 'on';
    const reviewAgentOn = data.reviewAgent === 'on';
    const automationsOn = data.automations === 'on';
    // Sync every feature SELECT from the push (board / subagents / skills /
    // terminal / review agent / automations): the toggle state follows the
    // server, so multiple tabs stay in sync without localStorage.
    for (const f of FEATURE_SELECTS) {
        const el = document.getElementById(f.id);
        const v = data[f.featureKey];
        if (el && typeof v === 'string' && el.value !== v) el.value = v;
    }
    const reindex = document.getElementById('code-index-reindex');
    if (reindex) reindex.hidden = data.codeIndex !== 'on';
    if (typeof data.codeIndexPhase === 'string' || typeof data.codeIndexLine === 'string') {
        applyCodeIndexFrame(data.codeIndexSeq, data.codeIndexPhase || '', data.codeIndexLine || '');
    }
    const boardTab = document.getElementById('board-tab');
    const wasVisible = boardTab && !boardTab.hidden;
    if (boardTab && boardTab.hidden === boardOn) boardTab.hidden = !boardOn;
    // The board agent prompt and the ticket cap are meaningful only while
    // the board feature is on (like the subagent model picker).
    for (const id of ['board-prompt-row', 'board-max-items-row']) {
        const row = document.getElementById(id);
        if (row) row.hidden = !boardOn;
    }
    // The automations TAB follows the flag exactly like the board tab:
    // shown only while the scheduler may fire. Turning it on requests the
    // snapshot; turning it off falls back to chat when the pane was active.
    const automationsTab = document.getElementById('automations-tab');
    if (automationsTab && automationsTab.hidden === automationsOn) automationsTab.hidden = !automationsOn;
    if (automationsOn && automationsPaneVisible()) requestAutomationsState();
    if (!automationsOn) {
        const automationsPane = document.getElementById('automations-pane');
        if (automationsPane && automationsPane.classList.contains('active')) deps.switchMainPane('chat');
    }
    const depthInput = document.getElementById('subagent-depth-input');
    if (depthInput && data.subagentMaxDepth > 0
        && String(depthInput.value) !== String(data.subagentMaxDepth)
        && !holdsDraft(depthInput, data.subagentMaxDepth)) {
        depthInput.value = String(data.subagentMaxDepth);
    }
    const limitInput = document.getElementById('subagent-limit-input');
    if (limitInput && data.subagentMaxConcurrent > 0
        && String(limitInput.value) !== String(data.subagentMaxConcurrent)
        && !holdsDraft(limitInput, data.subagentMaxConcurrent)) {
        limitInput.value = String(data.subagentMaxConcurrent);
    }
    if (boardOn && !wasVisible) requestBoardState();
    if (!boardOn) {
        const boardPane = document.getElementById('board-pane');
        if (boardPane && boardPane.classList.contains('active')) deps.switchMainPane('chat');
    }
    // The subagent model + effort pickers are meaningful only while
    // subagents are enabled. Gate the whole ROW (label + picker), like the
    // review-agent rows below: hiding only the inner picker left the
    // "Default subagent model" / "Subagent reasoning effort" labels
    // dangling over empty space whenever the feature is off (its default,
    // see config.Default), so the Subagents tab showed two orphan labels.
    for (const id of ['row-subagent-model-picker', 'row-subagent-thinking-picker']) {
        const row = document.getElementById(id);
        if (row) row.hidden = !subagentOn;
    }
    // The review-agent controls are meaningful only while the review
    // agent is on AND the board is on (the reviewer works on board
    // tickets; the trigger rides on the board manager).
    const reviewAgentRowsVisible = reviewAgentOn && boardOn;
    const reviewModelPicker = document.getElementById('review-agent-model-row');
    if (reviewModelPicker) reviewModelPicker.hidden = !reviewAgentRowsVisible;
    const reviewThinkingPicker = document.getElementById('review-agent-thinking-row');
    if (reviewThinkingPicker) reviewThinkingPicker.hidden = !reviewAgentRowsVisible;
    for (const id of ['board-review-prompt-row', 'review-max-rounds-row']) {
        const row = document.getElementById(id);
        if (row) row.hidden = !reviewAgentRowsVisible;
    }
    const ws = deps.getWs();
    const models = deps.getModels();
    const needsModels = isSettingsOpen() && (!models || models.length === 0)
        && ws && ws.readyState === WebSocket.OPEN;
    // ONE request for both pickers: a models reply refreshes every model
    // list at once (toolbar, subagent picker, board picker), so asking
    // twice for the subagent and the review-agent picker was a duplicated
    // round-trip that also re-rendered the toolbar list twice.
    if (needsModels && (subagentOn || reviewAgentRowsVisible || document.getElementById('code-index-model-input'))) {
        // Just enabled while the modal is open: fetch the catalog so the
        // picker is not stuck on "No models loaded".
        ws.send(JSON.stringify({ type: 'list_models' }));
    }
}

// Sends a feature-setting change over the existing config WS message
// (the same channel the server uses to push config to us).
export function sendFeatureConfig(fields) {
    const ws = deps.getWs();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    const pane = deps.getPane();
    ws.send(JSON.stringify(Object.assign({ type: 'config', sessionId: pane ? pane.id || '' : '' }, fields)));
}

// === Runtime config options: server-backed (config WS message) ===
// The settings-modal options below round-trip through the config
// message's ConfigFields mechanism: a change sends { type: 'config',
// configFields: [name], <prop>: value }, the server applies it (live
// or restart-staged) and pushes the current values back, which keeps
// every tab in sync. prop overrides the WSMessage property when it
// differs from the ConfigFields name (contextLimitConfig).
// Derived from the schema (components/settings-schema.js): every
// server-backed runtime control, in schema order. Adding a runtime setting
// is one schema entry — no second id/field list to keep in sync here.
const RUNTIME_CONTROLS = SETTINGS_SCHEMA.filter((e) => e.storage === 'server' && e.channel === 'runtime');
const contextBudgets = RUNTIME_CONTROLS.filter((e) => e.pin || e.field === 'contextLimit').map((e) => ({
    el: document.getElementById(e.id),
    pin: e.pin && document.getElementById('pin-' + e.pin),
    key: e.pin,
}));
const management = document.getElementById('context-management-select');
const contextNote = document.getElementById('context-overrides');

// The window is pinned by a positive value. The other five budgets use
// explicit pins so choosing a saved default (including zero) still counts.
function refreshContextControls(csv) {
    const keys = csv === undefined ? null : new Set(csv.split(',').map((key) => key.trim()));
    for (const { el, pin, key } of contextBudgets) {
        if (pin) {
            if (keys) pin.checked = keys.has(key);
            pin.hidden = management.value !== 'custom';
        }
        el.closest('.setting-row').hidden = management.value === 'auto';
        el.disabled = management.value === 'auto' || !!(pin && management.value === 'custom' && !pin.checked);
        el.hidden = el.disabled;
    }
    refreshContextAdvice();
}

export function refreshContextAdvice() {
    const data = deps?.getContext?.() || {};
    const mode = management.value;
    const parts = [mode === 'auto'
        ? 'Detect the model window and adapt all budgets. Saved limits and pins are ignored.'
        : mode === 'custom'
            ? 'A positive limit pins the window. Check budgets to pin their saved values; the rest adapt.'
            : 'Use all saved budgets, including zeros. Only a zero limit detects the window.'];
    const limit = mode === 'auto' ? 0 : Number(document.getElementById('context-limit-input').value);
    const reported = data.reportedLimit;
    if (reported && limit && reported !== limit) {
        parts.push(`Pinned: ${limit.toLocaleString()} tokens. Server reports ${reported.toLocaleString()}.`);
    }
    if (data.contextHint) parts.push(data.contextHint);
    else {
        const reserve = document.getElementById('compact-reserve-input');
        const windowSize = limit || reported || data.contextLimit || data.provisionalLimit;
        if (!reserve.disabled && windowSize && Number(reserve.value) >= windowSize) {
            parts.push('Reduce the reserve to leave room for input.');
        }
        const threshold = document.getElementById('compact-threshold-input');
        if (!threshold.disabled && threshold.value === '0') parts.push('Automatic compaction is off; long chats may fill the window.');
    }
    const text = parts.join(' ');
    if (contextNote.textContent !== text) contextNote.textContent = text;
}

for (const { pin } of contextBudgets) {
    if (!pin) continue;
    pin.addEventListener('change', () => {
        refreshContextControls();
        const value = contextBudgets.filter((e) => e.pin?.checked).map((e) => e.key).join(',');
        sendRuntimeConfig({ contextOverrides: { prop: 'contextOverrides', value } });
    });
}
refreshContextControls('');

// Sends one or more runtime-config changes: { field: {prop, value} }.
export function sendRuntimeConfig(changes) {
    const ws = deps.getWs();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    const payload = { type: 'config', configFields: [] };
    for (const field of Object.keys(changes)) {
        payload.configFields.push(field);
        const { prop, value } = changes[field];
        payload[prop] = value;
    }
    ws.send(JSON.stringify(payload));
}

function wireRuntimeControl(ctrl) {
    if (ctrl.type === 'overrides') return;
    const el = document.getElementById(ctrl.id);
    if (!el) return;
    // Track the draft lifecycle so a config push cannot eat an in-progress
    // edit (see holdsDraft).
    trackDraft(el);
    el.addEventListener('change', () => {
        if (el.disabled) return;
        if (ctrl.field === 'contextManagement') refreshContextControls();
        if (ctrl.pin || ctrl.field === 'contextLimit') refreshContextAdvice();
        if (ctrl.field === 'codeIndexProvider') refreshEmbeddingModels();
        if (ctrl.field === 'codeIndexRerankProvider') refreshRerankModels();
        let value = el.value;
        if (el.type === 'number') {
            // Fractional fields (e.g. #compact-threshold-input, step="0.05")
            // must be parsed as floats; integer-step fields stay integers.
            const step = parseFloat(el.step || '1');
            const n = Number.isFinite(step) && step % 1 === 0
                ? parseInt(el.value, 10)
                : parseFloat(el.value);
            if (!Number.isFinite(n)) return;
            value = n;
        }
        sendRuntimeConfig({ [ctrl.field]: { prop: ctrl.prop || ctrl.field, value } });
    });
}
RUNTIME_CONTROLS.forEach(wireRuntimeControl);

// "Reset to default" for the prompt templates: send the explicit
// empty value; the server resolves it back to the built-in default
// and the next push re-populates the textarea with it.
const PROMPT_RESET_BUTTONS = SETTINGS_SCHEMA
    .filter((e) => e.resetToDefault)
    .map((e) => ({ id: e.resetId, field: e.field }));
for (const b of PROMPT_RESET_BUTTONS) {
    const el = document.getElementById(b.id);
    if (!el) continue;
    el.addEventListener('click', () => sendRuntimeConfig({ [b.field]: { prop: b.field, value: '' } }));
}

// The last provider list, so a models reply can refill the embedding model
// dropdown without a config push.
let embeddingProviders = [];

function fillSelect(select, options, current) {
    select.replaceChildren();
    for (const [value, text] of options) {
        const opt = document.createElement('option');
        opt.value = value;
        opt.textContent = text;
        select.appendChild(opt);
    }
    select.value = current;
}

// fillCodeIndexProviders lists the configured provider names. The blank
// choice leaves the code index off. A saved name that is no longer in the
// list stays visible so the push does not silently switch the selection.
function fillCodeIndexProviders(select, providers, current, blankLabel) {
    const names = [];
    const seen = new Set();
    for (const p of providers || []) {
        const name = p && p.name;
        if (!name || seen.has(name)) continue;
        seen.add(name);
        const url = p.baseUrl ? ' — ' + p.baseUrl : '';
        names.push([name, name + url]);
    }
    if (current && !seen.has(current)) names.push([current, current]);
    fillSelect(select, [['', blankLabel || 'Not set']].concat(names), current);
}

// fillCodeIndexModels lists the models that belong to the chosen provider.
// A named provider's blank choice means that provider's own model. An empty
// provider lists no models, because the code index is off.
function fillCodeIndexModels(select, providers, models, providerName, current, blankOverride) {
    if (!providerName) {
        const blank = blankOverride || 'Choose a model';
        const options = [['', blank]];
        if (current) options.push([current, current]);
        fillSelect(select, options, current || '');
        return;
    }
    const owner = providerName;
    const provider = (providers || []).find((p) => p && p.name === providerName);
    // The default profile's model is the chat model, which is not an
    // embedding model. Leave it blank so the user must choose one.
    const saved = provider && provider.name !== 'default' && provider.model ? provider.model : '';
    let blank = saved ? "Provider's model (" + saved + ')' : 'Choose a model';
    if (blankOverride) blank = blankOverride;
    const ids = [];
    const seen = new Set();
    for (const m of models || []) {
        if (!m || !m.id) continue;
        if ((m.provider || 'default') !== owner) continue;
        if (seen.has(m.id)) continue;
        seen.add(m.id);
        ids.push(m.id);
    }
    const options = [['', blank]].concat(ids.map((id) => [id, id]));
    if (current && !seen.has(current)) options.push([current, current]);
    fillSelect(select, options, current);
}

// fillRerankModels lists models for the rerank dropdown. A named rerank
// provider can leave the model blank and use its own. Embedding provider
// has no such default: the embedding model is not a rerank model.
function fillRerankModels(select, providers, models, rerankProvider, embedProvider, current) {
    if (rerankProvider) {
        fillCodeIndexModels(select, providers, models, rerankProvider, current);
        return;
    }
    fillCodeIndexModels(select, providers, models, embedProvider || '', current, 'Choose a model');
}

function refreshRerankModels() {
    const select = document.getElementById('code-index-rerank-model-input');
    const rerankProvider = document.getElementById('code-index-rerank-provider-input');
    const embedProvider = document.getElementById('code-index-provider-input');
    if (!select || select.tagName !== 'SELECT') return;
    const current = select.value || '';
    if (holdsDraft(select, current)) return;
    fillRerankModels(select, embeddingProviders, deps.getModels(), rerankProvider ? rerankProvider.value : '', embedProvider ? embedProvider.value : '', current);
}

// refreshEmbeddingModels refills the model dropdown after the catalog
// arrives. A config push is not required.
export function refreshEmbeddingModels() {
    const select = document.getElementById('code-index-model-input');
    const provider = document.getElementById('code-index-provider-input');
    if (select && select.tagName === 'SELECT') {
        const current = select.value || '';
        if (!holdsDraft(select, current)) {
            fillCodeIndexModels(select, embeddingProviders, deps.getModels(), provider ? provider.value : '', current);
        }
    }
    refreshRerankModels();
}

// Applies the runtime-config values from the server push to the
// controls, updates the secret placeholders, and renders the
// restart banner. Values not present in the push are left as-is.
export function applyRuntimeSettings(data) {
    for (const ctrl of RUNTIME_CONTROLS) {
        if (ctrl.type === 'overrides') continue;
        const el = document.getElementById(ctrl.id);
        if (!el) continue;
        let v = data[ctrl.prop || ctrl.field];
        // Legacy configs have no management mode. Zero budgets may be
        // omitted by the wire encoder, including a cleared window pin.
        if (ctrl.field === 'contextManagement') v = v || 'manual';
        if (ctrl.pin || ctrl.field === 'contextLimit') v ??= ctrl.type === 'number' ? 0 : 'off';
        // An empty provider is omitted from the push. The dropdown's blank
        // choice is that empty value, so a missing field means the code index is off.
        if (ctrl.field === 'codeIndexProvider' && el.tagName === 'SELECT') {
            const current = typeof v === 'string' ? v : '';
            if (Array.isArray(data.providers)) embeddingProviders = data.providers;

            if (holdsDraft(el, current)) continue;
            fillCodeIndexProviders(el, embeddingProviders, current);
            continue;
        }
        if (ctrl.field === 'codeIndexModel' && el.tagName === 'SELECT') {
            const current = typeof v === 'string' ? v : '';
            if (holdsDraft(el, current)) continue;
            const providerEl = document.getElementById('code-index-provider-input');
            const providerName = providerEl ? providerEl.value : (typeof data.codeIndexProvider === 'string' ? data.codeIndexProvider : '');
            fillCodeIndexModels(el, embeddingProviders, deps.getModels(), providerName, current);
            continue;
        }
        if (ctrl.field === 'codeIndexRerankProvider' && el.tagName === 'SELECT') {
            const current = typeof v === 'string' ? v : '';
            if (holdsDraft(el, current)) continue;
            fillCodeIndexProviders(el, embeddingProviders, current, 'Embedding provider');
            continue;
        }
        if (ctrl.field === 'codeIndexRerankModel' && el.tagName === 'SELECT') {
            const current = typeof v === 'string' ? v : '';
            if (holdsDraft(el, current)) continue;
            const rerankEl = document.getElementById('code-index-rerank-provider-input');
            const embedEl = document.getElementById('code-index-provider-input');
            const rerankName = rerankEl ? rerankEl.value : (typeof data.codeIndexRerankProvider === 'string' ? data.codeIndexRerankProvider : '');
            const embedName = embedEl ? embedEl.value : (typeof data.codeIndexProvider === 'string' ? data.codeIndexProvider : '');
            fillRerankModels(el, embeddingProviders, deps.getModels(), rerankName, embedName, current);
            continue;
        }
        if (v === undefined) continue;
        // Do not overwrite an in-progress edit (see holdsDraft).
        if (holdsDraft(el, v)) continue;
        if (el.type === 'number') {
            if (String(el.value) !== String(v)) el.value = String(v);
        } else if (el.value !== String(v)) {
            el.value = String(v);
        }
    }
    refreshContextControls(data.contextOverrides || '');
    const searchKeyEl = document.getElementById('web-search-api-key-input');
    if (searchKeyEl) searchKeyEl.placeholder = data.webSearchApiKeySet ? 'API key (blank keeps stored)' : 'API key';
    const authTokenEl = document.getElementById('web-auth-token-input');
    if (authTokenEl) authTokenEl.placeholder = data.webAuthTokenSet ? 'Token set (blank keeps stored)' : 'Auth token';
    // Status display: the host/token/row controls are meaningless only when
    // the reporter is explicitly off — 'auto' (the default) probes, so they
    // must stay visible there too. The runtime channel has no generic row
    // gating, so the gate follows the pushed value here.
    const statusOn = data.statusDisplay !== 'off';
    for (const id of ['status-display-host-row', 'status-display-token-row', 'status-display-source-row']) {
        const row = document.getElementById(id);
        if (row) row.hidden = !statusOn;
    }
    const statusTokenEl = document.getElementById('status-display-token-input');
    if (statusTokenEl) statusTokenEl.placeholder = data.statusDisplayTokenSet ? 'Token set (blank keeps stored)' : 'Token';
    const banner = document.getElementById('restart-banner');
    if (banner) {
        if (Array.isArray(data.restartRequired) && data.restartRequired.length > 0) {
            // Icon + text nodes (no innerHTML: the list is server data).
            const warnIcon = document.createElement('span');
            warnIcon.className = 'banner-icon';
            warnIcon.innerHTML = icon('alert');
            banner.replaceChildren(
                warnIcon,
                ' Restart gogen for these to take effect: ' + data.restartRequired.join(', ')
            );
            banner.hidden = false;
        } else {
            banner.hidden = true;
        }
    }
    // Subagent default model: the server pushes the current value
    // ("" = inherit, included even when empty so a clear by another
    // tab syncs here too).
    if (data.subagentModel !== undefined) {
        deps.setSubagentModel(data.subagentModel || '');
        if (isSettingsOpen()) {
            // Model-aware effort options follow the pushed model.
            deps.renderSubagentPicker();
        }
    }
    // Subagent reasoning effort: the server pushes the current
    // value ("" = inherit, pointer-carried so a clear by another
    // tab syncs here too), like the model above.
    if (data.subagentThinkingLevel !== undefined) {
        deps.setSubagentThinkingLevel(data.subagentThinkingLevel || '');
        if (isSettingsOpen()) deps.renderSubagentPicker();
    }
    // Board start prompt template (resolved by the server: empty
    // config → built-in default): the "Start agent" popover's pen
    // editor pre-fills from it.
    if (data.boardStartPrompt !== undefined) {
        setBoardStartPrompt(data.boardStartPrompt || '');
    }
    // Review agent default model + reasoning effort: the server
    // pushes the current values ("" = cascade / inherit, pointer-carried
    // so a clear by another tab syncs here too), like the subagent
    // picker above.
    if (data.reviewAgentModel !== undefined) {
        deps.setReviewAgentModel(data.reviewAgentModel || '');
        if (isSettingsOpen()) deps.renderReviewAgentPicker();
    }
    if (data.reviewAgentThinkingLevel !== undefined) {
        deps.setReviewAgentThinkingLevel(data.reviewAgentThinkingLevel || '');
        if (isSettingsOpen()) deps.renderReviewAgentPicker();
    }
}

// === MCP server list: server-backed (mcp_save / mcp_delete / test_mcp) ===
// The configured server list follows the config push (applyMCPSettings).
// The form is the editor: Add / Save upserts by name (mcp_save), a row's
// Edit fills it, Delete removes it (mcp_delete), and Test probes either a
// saved row by name or the typed command/args/env (test_mcp) — the probe
// never registers anything. Changes are restart-scoped: the server persists
// the list and pushes it back, but the MCP manager is built at startup.
const mcpServerListEl = document.getElementById('mcp-server-list');
const mcpTestNameInput = document.getElementById('mcp-test-name');
const mcpTestCommandInput = document.getElementById('mcp-test-command');
const mcpTestArgsInput = document.getElementById('mcp-test-args');
const mcpTestEnvInput = document.getElementById('mcp-test-env');
const mcpTestBtn = document.getElementById('mcp-test-btn');
const mcpSaveBtn = document.getElementById('mcp-save-btn');
const mcpTestResult = document.getElementById('mcp-test-result');

function renderMCPServerList(servers) {
    if (!mcpServerListEl || !Array.isArray(servers)) return;
    mcpServerListEl.innerHTML = '';
    if (servers.length === 0) {
        mcpServerListEl.textContent = 'No MCP servers configured. Fill in the form below and press Add / Save.';
        mcpServerListEl.className = 'settings-note';
        return;
    }
    mcpServerListEl.className = 'mcp-server-list';
    for (const s of servers) {
        const row = document.createElement('div');
        row.className = 'provider-row';
        const info = document.createElement('span');
        info.className = 'provider-row-info';
        info.textContent = s.name + '  ·  ' + s.command + (s.args && s.args.length ? '  ' + s.args.join(' ') : '') + (s.envSet ? '  ·  env •••' : '') + (s.host ? '  ·  this process' : '');
        row.appendChild(info);
        const actions = document.createElement('span');
        actions.className = 'provider-row-actions';
        // Host servers (GOGEN_MCP_EXTRA) are started by the host: they are
        // listed for visibility only — not testable, editable or deletable
        // here (the host owns their command line).
        if (!s.host) {
            const testBtn = document.createElement('button');
            testBtn.type = 'button';
            testBtn.textContent = 'Test';
            testBtn.title = 'Test connectivity and list tools';
            testBtn.addEventListener('click', () => {
                showMCPTest('Testing ' + s.name + '…', '');
                // Probed by name: the server resolves the stored
                // command/args/env (the env values never reach the page).
                sendMCPTest({ name: s.name });
            });
            actions.appendChild(testBtn);
            const editBtn = document.createElement('button');
            editBtn.type = 'button';
            editBtn.textContent = 'Edit';
            editBtn.title = 'Load this server into the form below';
            editBtn.addEventListener('click', () => {
                mcpTestNameInput.value = s.name;
                mcpTestCommandInput.value = s.command || '';
                mcpTestArgsInput.value = (s.args || []).join(' ');
                // Leave env blank: an empty env on save keeps the stored
                // values, so editing a row cannot wipe its secrets.
                mcpTestEnvInput.value = '';
                mcpTestNameInput.focus();
            });
            actions.appendChild(editBtn);
            const delBtn = document.createElement('button');
            delBtn.type = 'button';
            delBtn.textContent = 'Delete';
            delBtn.title = 'Remove this MCP server (restart required)';
            delBtn.addEventListener('click', () => {
                if (!window.confirm(`Remove MCP server ${s.name}? It keeps running until gogen restarts.`)) return;
                sendMCPOp('mcp_delete', { name: s.name });
            });
            actions.appendChild(delBtn);
        }
        row.appendChild(actions);
        mcpServerListEl.appendChild(row);
    }
}

// sendMCPOp sends one MCP server-list mutation (mcp_save / mcp_delete).
function sendMCPOp(type, op) {
    const ws = deps.getWs();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(JSON.stringify({ type, mcpOp: op }));
}

export function showMCPTest(text, kind) {
    if (!mcpTestResult) return;
    mcpTestResult.textContent = text;
    mcpTestResult.className = 'settings-note' + (kind ? ' ' + kind : '');
}

function sendMCPTest(req) {
    const ws = deps.getWs();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(JSON.stringify({ type: 'test_mcp', mcpTest: req }));
}

// "KEY=VALUE KEY2=VALUE2" → { KEY: VALUE, KEY2: VALUE2 } (invalid
// parts silently dropped).
function parseEnvInput(raw) {
    const env = {};
    for (const part of String(raw || '').trim().split(/\s+/)) {
        if (!part) continue;
        const eq = part.indexOf('=');
        if (eq <= 0) continue;
        env[part.slice(0, eq)] = part.slice(eq + 1);
    }
    return env;
}

// Name of an mcp_save whose confirmation we are waiting for. The server
// answers a save with a config push (the row appears) or a notice error
// (nothing was persisted), so "Saved" is claimed from the PUSH, never
// optimistically: a refused save (host server, blank command, persist
// error) used to leave "Saved <name>" in the modal next to the error toast.
let pendingMCPSave = null;

export function applyMCPSettings(data) {
    if (Array.isArray(data.mcpServers)) {
        renderMCPServerList(data.mcpServers);
        if (pendingMCPSave !== null) {
            // A non-host row with that name means the server persisted it.
            const saved = data.mcpServers.some((s) => s && s.name === pendingMCPSave && !s.host);
            if (saved) {
                const name = pendingMCPSave;
                pendingMCPSave = null;
                showMCPTest('Saved ' + name + ' — restart gogen for MCP changes to take effect.', '');
            }
        }
    }
}

/**
 * Clears the pending mcp_save marker when the server refused the op (the
 * error itself arrives as a notice toast, see app.js handleNotice).
 */
export function noteMCPOpFailed() {
    if (pendingMCPSave === null) return;
    pendingMCPSave = null;
    showMCPTest('', '');
}

if (mcpTestBtn) {
    mcpTestBtn.addEventListener('click', () => {
        showMCPTest('Testing…', '');
        const rawArgs = mcpTestArgsInput.value.trim();
        sendMCPTest({
            name: mcpTestNameInput.value.trim(),
            command: mcpTestCommandInput.value.trim(),
            args: rawArgs ? rawArgs.split(/\s+/) : [],
            env: parseEnvInput(mcpTestEnvInput.value),
        });
    });
}

// Add / Save: upserts the form's entry by name. A blank env keeps the stored
// values for an existing server (the form never shows them), and a blank
// command on an existing server keeps the stored command.
if (mcpSaveBtn) {
    mcpSaveBtn.addEventListener('click', () => {
        const name = mcpTestNameInput.value.trim();
        if (!name) {
            showMCPTest('A server name is required.', 'error');
            mcpTestNameInput.focus();
            return;
        }
        const rawArgs = mcpTestArgsInput.value.trim();
        const op = {
            name,
            command: mcpTestCommandInput.value.trim(),
            args: rawArgs ? rawArgs.split(/\s+/) : [],
            env: parseEnvInput(mcpTestEnvInput.value),
        };
        pendingMCPSave = name;
        showMCPTest('Saving ' + name + '…', '');
        sendMCPOp('mcp_save', op);
    });
}

// === Providers: server-backed list (config WS message) ===
// The list follows the config push (applyProviderSettings); the
// add/edit/delete/test actions round-trip through provider_save /
// provider_delete / test_provider. Keys are never pushed — only the
// apiKeySet flag — and the storage warning renders the actual config
// file path from the server.
const providerListEl = document.getElementById('provider-list');
const providerWarningPath = document.getElementById('provider-config-path');
const providerNameInput = document.getElementById('provider-name');
const providerBaseURLInput = document.getElementById('provider-base-url');
const providerKeyInput = document.getElementById('provider-api-key');
const providerModelInput = document.getElementById('provider-model');
const providerAPIInput = document.getElementById('provider-api');
const providerOverridesList = document.getElementById('provider-overrides-list');
const providerOverridesNote = document.getElementById('provider-overrides-note');
const providerOverrideModelInput = document.getElementById('provider-override-model');
const providerOverrideModelsList = document.getElementById('provider-override-models');
const providerOverrideAPIInput = document.getElementById('provider-override-api');
const providerOverrideAddBtn = document.getElementById('provider-override-add');
const providerAddBtn = document.getElementById('provider-add-btn');
const providerTestBtn = document.getElementById('provider-test-btn');
const providerTestResult = document.getElementById('provider-test-result');

function sendProviderOp(type, fields) {
    const ws = deps.getWs();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(JSON.stringify({ type, providerOp: fields }));
}

export function showProviderTest(text, kind) {
    if (!providerTestResult) return;
    providerTestResult.textContent = text;
    providerTestResult.className = 'settings-note' + (kind ? ' ' + kind : '');
}

// Per-model dialect overrides for the provider currently being added/edited.
// Persisted through provider_save; the default profile has no file slot for
// them (its auto-detection is overridable only with the API selector above).
let providerOverrides = {};
let providerOverridesEditable = false;

function renderProviderOverrides() {
    if (!providerOverridesList) return;
    providerOverridesList.innerHTML = '';
    const models = Object.keys(providerOverrides).sort();
    for (const model of models) {
        const row = document.createElement('div');
        row.className = 'provider-override-row';
        const info = document.createElement('span');
        const api = providerOverrides[model] && providerOverrides[model].api;
        info.textContent = model + (api ? '  ·  ' + api : '');
        row.appendChild(info);
        const remove = document.createElement('button');
        remove.type = 'button';
        remove.textContent = 'Remove';
        remove.disabled = !providerOverridesEditable;
        remove.addEventListener('click', () => {
            delete providerOverrides[model];
            renderProviderOverrides();
        });
        row.appendChild(remove);
        providerOverridesList.appendChild(row);
    }
    if (providerOverridesNote) {
        providerOverridesNote.textContent = providerOverridesEditable
            ? ''
            : 'Per-model overrides are available on named providers; use the API selector for the default profile.';
    }
}

// fillOverrideModels lists the models the provider serves (from the live
// catalog) as datalist suggestions for the override model field.
function fillOverrideModels(providerName) {
    if (!providerOverrideModelsList) return;
    providerOverrideModelsList.innerHTML = '';
    const want = providerName || 'default';
    for (const m of deps.getModels() || []) {
        if ((m.provider || 'default') !== want) continue;
        const opt = document.createElement('option');
        opt.value = m.id;
        providerOverrideModelsList.appendChild(opt);
    }
}

function applyProviderToForm(p) {
    providerNameInput.value = p.name;
    providerBaseURLInput.value = p.baseUrl || '';
    providerKeyInput.value = '';
    providerModelInput.value = p.model || '';
    if (providerAPIInput) providerAPIInput.value = p.api || '';
    providerKeyInput.placeholder = p.apiKeySet ? 'API key (blank keeps stored)' : 'API key';
    providerOverrides = {};
    providerOverridesEditable = p.deletable === true;
    if (p.modelOverrides) {
        for (const [model, ov] of Object.entries(p.modelOverrides)) {
            if (model) providerOverrides[model] = { api: (ov && ov.api) || '' };
        }
    }
    renderProviderOverrides();
    fillOverrideModels(p.name);
    providerNameInput.focus();
}

if (providerOverrideAddBtn) {
    providerOverrideAddBtn.addEventListener('click', () => {
        if (!providerOverridesEditable) {
            deps.showToast('Per-model overrides are available on named providers', 'error');
            return;
        }
        const model = providerOverrideModelInput ? providerOverrideModelInput.value.trim() : '';
        if (!model) {
            deps.showToast('Model ID is required for an override', 'error');
            return;
        }
        const api = providerOverrideAPIInput ? providerOverrideAPIInput.value : '';
        providerOverrides[model] = { api };
        if (providerOverrideModelInput) providerOverrideModelInput.value = '';
        renderProviderOverrides();
    });
}

function renderProviderList(providers) {
    if (!providerListEl || !Array.isArray(providers)) return;
    providerListEl.innerHTML = '';
    for (const p of providers) {
        const row = document.createElement('div');
        row.className = 'provider-row';
        const info = document.createElement('span');
        info.className = 'provider-row-info';
        info.textContent = p.name + (p.baseUrl ? '  ·  ' + p.baseUrl : '')
            + (p.api && p.api !== 'auto' ? '  ·  ' + p.api : '')
            + (p.apiKeySet ? '  ·  key •••' : '');
        row.appendChild(info);
        const actions = document.createElement('span');
        actions.className = 'provider-row-actions';
        const testBtn = document.createElement('button');
        testBtn.type = 'button';
        testBtn.textContent = 'Test';
        testBtn.title = 'Test connectivity and list models';
        testBtn.addEventListener('click', () => {
            showProviderTest('Testing ' + p.name + '…', '');
            sendProviderOp('test_provider', { name: p.name, baseUrl: p.baseUrl, model: p.model });
        });
        actions.appendChild(testBtn);
        const editBtn = document.createElement('button');
        editBtn.type = 'button';
        editBtn.textContent = 'Edit';
        editBtn.addEventListener('click', () => applyProviderToForm(p));
        actions.appendChild(editBtn);
        const delBtn = document.createElement('button');
        delBtn.type = 'button';
        delBtn.textContent = 'Delete';
        delBtn.disabled = !p.deletable;
        if (p.deletable) {
            delBtn.title = 'Remove this provider';
            delBtn.addEventListener('click', () => {
                if (!confirm('Delete provider "' + p.name + '"? Its models will disappear from the picker.')) return;
                showProviderTest('', '');
                sendProviderOp('provider_delete', { name: p.name });
            });
        } else {
            delBtn.title = 'The default profile is built from the legacy config fields';
        }
        actions.appendChild(delBtn);
        row.appendChild(actions);
        providerListEl.appendChild(row);
    }
}

// Last-seen provider list (JSON): a change means a provider was
// added/edited/deleted, so the model catalog must be re-fetched —
// the picker's availableModels is otherwise a stale snapshot.
let lastProvidersJson = null;

export function applyProviderSettings(data) {
    if (Array.isArray(data.providers)) {
        const json = JSON.stringify(data.providers);
        if (json !== lastProvidersJson) {
            lastProvidersJson = json;
            // Re-request the aggregated catalog so the new provider's
            // models appear in the picker (and deleted ones drop).
            deps.requestModels();
        }
        renderProviderList(data.providers);
    }
    if (data.configFilePath && providerWarningPath) {
        providerWarningPath.textContent = data.configFilePath;
    }
}

function testProviderForm() {
    const name = providerNameInput.value.trim();
    const baseUrl = providerBaseURLInput.value.trim();
    const model = providerModelInput.value.trim();
    showProviderTest('Testing…', '');
    // Testing a saved provider by name uses its stored key; the
    // add-form test carries the typed endpoint (key included).
    sendProviderOp('test_provider', {
        name, baseUrl, apiKey: providerKeyInput.value, model,
        api: providerAPIInput ? providerAPIInput.value : '',
    });
}

if (providerAddBtn) {
    providerAddBtn.addEventListener('click', () => {
        const name = providerNameInput.value.trim();
        if (!name) {
            deps.showToast('Provider name is required', 'error');
            return;
        }
        const baseUrl = providerBaseURLInput.value.trim();
        const apiKey = providerKeyInput.value;
        const model = providerModelInput.value.trim();
        const api = providerAPIInput ? providerAPIInput.value : '';
        // The default profile has no file slot for per-model overrides; only
        // send them for named providers (nil = keep stored).
        const op = { name, baseUrl, apiKey, model, api };
        if (name !== 'default') op.modelOverrides = providerOverrides;
        sendProviderOp('provider_save', op);
        providerKeyInput.value = '';
        providerKeyInput.placeholder = 'API key (blank keeps stored)';
        showProviderTest('', '');
    });
}
if (providerTestBtn) {
    providerTestBtn.addEventListener('click', testProviderForm);
}

// === Theme: detect system preference, allow override ===
const prefersDark = window.matchMedia('(prefers-color-scheme: dark)');
const savedTheme = storageGet('gogen-theme') || 'auto';

function resolveTheme(preference) {
    if (preference === 'auto' || !preference) return prefersDark.matches ? 'dark' : 'light';
    return preference;
}

function applyTheme(preference) {
    const resolved = resolveTheme(preference);
    document.documentElement.classList.toggle('light', resolved === 'light');
    storageSet('gogen-theme', preference);
    // Keep select in sync
    if (themeSelect.value !== preference) themeSelect.value = preference;
    // Address-bar color follows the theme.
    const themeMeta = document.querySelector('meta[name="theme-color"]');
    // Keep in sync with --bg in styles.css (:root / :root.light).
    if (themeMeta) themeMeta.setAttribute('content', resolved === 'light' ? '#f7f8fa' : '#131418');
    // Switch Monaco theme to match
    setMonacoTheme(resolved === 'light');
}

// Initialize
themeSelect.value = savedTheme;
applyTheme(savedTheme);

// Listen for OS theme changes (only affects "auto" mode)
prefersDark.addEventListener('change', () => {
    const pref = storageGet('gogen-theme') || 'auto';
    if (pref === 'auto') applyTheme('auto');
});

themeSelect.addEventListener('change', () => {
    applyTheme(themeSelect.value);
});

// === Chat reading width: full width (default) or a centered column ===
// Purely presentational and per-browser (localStorage), like the theme
// above. Toggling a class on #messages lets styles.css cap each transcript
// item to a readable column; the CSS collapses to full width once the
// viewport is narrower than the column, so no JS width math is needed.
const chatWidthSelect = document.getElementById('chat-width-select');
const savedChatWidth = storageGet('gogen_chat_width') || 'full';

function applyChatWidth(value) {
    const msgs = document.getElementById('messages');
    if (msgs) msgs.classList.toggle('chat-column', value === 'comfortable');
}

if (chatWidthSelect) {
    chatWidthSelect.value = savedChatWidth;
    chatWidthSelect.addEventListener('change', () => {
        storageSet('gogen_chat_width', chatWidthSelect.value);
        applyChatWidth(chatWidthSelect.value);
    });
    applyChatWidth(savedChatWidth);
}
// Cross-tab sync (mirrors the other local preferences).
window.addEventListener('storage', (e) => {
    if (e.key === 'gogen_chat_width') {
        const val = e.newValue || 'full';
        if (chatWidthSelect && chatWidthSelect.value !== val) chatWidthSelect.value = val;
        applyChatWidth(val);
    }
});

// === File-click behavior: persist and apply ===
const fileClickSelect = document.getElementById('file-click-behavior');
const savedFileClick = storageGet('gogen_file_click_behavior') || 'open';
fileClickSelect.value = savedFileClick;
fileClickSelect.addEventListener('change', () => {
    storageSet('gogen_file_click_behavior', fileClickSelect.value);
});
// Listen for storage changes from other tabs
window.addEventListener('storage', (e) => {
    if (e.key === 'gogen_file_click_behavior') {
        const val = e.newValue || 'open';
        if (fileClickSelect.value !== val) fileClickSelect.value = val;
    }
});

// === Chat diff viewer: static tokenizer pre (default) or full Monaco editor ===
const diffViewerSelect = document.getElementById('chat-diff-viewer');
const savedDiffViewer = storageGet('gogen_chat_diff_viewer') || 'tokenizer';
diffViewerSelect.value = savedDiffViewer;
diffViewerSelect.addEventListener('change', () => {
    storageSet('gogen_chat_diff_viewer', diffViewerSelect.value);
});
window.addEventListener('storage', (e) => {
    if (e.key === 'gogen_chat_diff_viewer') {
        const val = e.newValue || 'tokenizer';
        if (diffViewerSelect.value !== val) diffViewerSelect.value = val;
    }
});

// The chat diff viewer is either a static line-numbered <pre>
// (default) or a full Monaco editor — a user setting
// (gogen_chat_diff_viewer). Reads storage directly so it works
// regardless of when the settings UI initializes.
export function diffViewerMode() {
    return storageGet('gogen_chat_diff_viewer') === 'monaco' ? 'monaco' : 'tokenizer';
}

// === Editor preferences: persist and apply to the live Monaco editor ===
const editorMinimapSelect = document.getElementById('editor-minimap');
const editorWordwrapSelect = document.getElementById('editor-wordwrap');
const editorStickySelect = document.getElementById('editor-sticky');
const editorFontsizeInput = document.getElementById('editor-fontsize');

function clampFontSize(v) {
    // Mirror getEditorPrefs() clamping so the control can never show a
    // value the editor won't actually apply.
    const min = parseInt(editorFontsizeInput?.min || '8', 10);
    const max = parseInt(editorFontsizeInput?.max || '32', 10);
    let n = parseInt(v, 10);
    if (!Number.isFinite(n)) n = 13;
    return Math.max(min, Math.min(max, n));
}

function initEditorPrefControl(control, key, dflt) {
    if (!control) return;
    const saved = storageGet(key) || dflt;
    control.value = saved;
    control.addEventListener('change', () => {
        if (control.type === 'number') {
            // Keep the visible value in sync with what the editor will
            // actually apply (getEditorPrefs clamps to [min, max]).
            control.value = String(clampFontSize(control.value));
        }
        storageSet(key, control.value);
        applyEditorPrefs();
    });
}
initEditorPrefControl(editorMinimapSelect, 'gogen_editor_minimap', 'off');
initEditorPrefControl(editorWordwrapSelect, 'gogen_editor_wordwrap', 'on');
initEditorPrefControl(editorStickySelect, 'gogen_editor_sticky', 'on');
initEditorPrefControl(editorFontsizeInput, 'gogen_editor_fontsize', '13');
// Keep editor prefs in sync across tabs (mirrors the other settings).
window.addEventListener('storage', (e) => {
    let changed = false;
    if (e.key === 'gogen_editor_minimap' && editorMinimapSelect) {
        editorMinimapSelect.value = e.newValue || 'off';
        changed = true;
    } else if (e.key === 'gogen_editor_wordwrap' && editorWordwrapSelect) {
        editorWordwrapSelect.value = e.newValue || 'on';
        changed = true;
    } else if (e.key === 'gogen_editor_sticky' && editorStickySelect) {
        editorStickySelect.value = e.newValue || 'on';
        changed = true;
    } else if (e.key === 'gogen_editor_fontsize' && editorFontsizeInput) {
        editorFontsizeInput.value = String(clampFontSize(e.newValue || '13'));
        changed = true;
    }
    if (changed) applyEditorPrefs();
});

// === Desktop notifications ===
const notificationsSelect = document.getElementById('notifications-select');
const savedNotifications = storageGet('gogen_notifications') || 'off';
notificationsSelect.value = savedNotifications;
notificationsSelect.addEventListener('change', () => {
    setNotificationPref(notificationsSelect.value);
});
window.addEventListener('storage', (e) => {
    if (e.key === 'gogen_notifications') {
        const val = e.newValue || 'off';
        if (notificationsSelect.value !== val) notificationsSelect.value = val;
    }
});

// === Show reply model (Settings → Chat): per-bubble model chip ===
const showReplyModelSelect = document.getElementById('show-reply-model');
const savedShowReplyModel = storageGet('gogen_show_reply_model') || 'off';
if (showReplyModelSelect) {
    showReplyModelSelect.value = savedShowReplyModel;
    showReplyModelSelect.addEventListener('change', () => {
        storageSet('gogen_show_reply_model', showReplyModelSelect.value);
        deps.applyReplyModelChips();
    });
}
window.addEventListener('storage', (e) => {
    if (e.key === 'gogen_show_reply_model') {
        const val = e.newValue || 'off';
        if (showReplyModelSelect && showReplyModelSelect.value !== val) {
            showReplyModelSelect.value = val;
        }
        deps.applyReplyModelChips();
    }
});

// "Show reply model" (Settings → Chat): true when the per-bubble
// model chip preference is on. app.js's per-bubble render hook
// reads the preference through this (it stays in app.js).
export function getShowReplyModelPref() {
    return (storageGet('gogen_show_reply_model') || 'off') === 'on';
}

// === Accent color: persist and apply ===
const accentInput = document.getElementById('accent-color-input');

// The soft accent variant is derived in CSS via color-mix, but the
// FILLED variant (--accent-bg, primary buttons) must keep white label
// text at WCAG AA (4.5:1) for ANY accent the user picks — a fixed
// per-theme fill cannot follow an arbitrary hue. So JS computes it:
// the accent's hue darkened until white text passes (see accentBgFor).
// Without a custom accent the CSS fallbacks in styles.css apply.
function applyAccentColor(hex) {
    if (!hex) {
        document.documentElement.style.removeProperty('--user-accent');
        document.documentElement.style.removeProperty('--user-accent-bg');
        return;
    }
    document.documentElement.style.setProperty('--user-accent', hex);
    const bg = accentBgFor(hex);
    if (bg) document.documentElement.style.setProperty('--user-accent-bg', bg);
}

// Returns the filled-accent color for the given hex: same hue, darkened
// (in HSL lightness) until white text reaches 4.5:1 contrast. Starts at
// the accent's own lightness (capped at 50% so it never lightens) — a
// dark enough accent is used as-is. Black always passes, so the loop
// always converges; the final return is unreachable except for
// malformed input that slipped past the hex check.
function accentBgFor(hex) {
    const m = /^#?([0-9a-f]{6})$/i.exec(String(hex || '').trim());
    if (!m) return null;
    const r0 = parseInt(m[1].slice(0, 2), 16) / 255;
    const g0 = parseInt(m[1].slice(2, 4), 16) / 255;
    const b0 = parseInt(m[1].slice(4, 6), 16) / 255;
    const [h, s, l] = rgbToHsl(r0, g0, b0);
    for (let light = Math.min(l, 0.5); light >= 0; light -= 0.02) {
        const [r, g, b] = hslToRgb(h, s, light);
        if (contrastAgainstWhite(r, g, b) >= 4.5) return toHex(r, g, b);
    }
    return '#000000';
}

function rgbToHsl(r, g, b) {
    const max = Math.max(r, g, b), min = Math.min(r, g, b);
    const l = (max + min) / 2;
    if (max === min) return [0, 0, l];
    const d = max - min;
    const s = l > 0.5 ? d / (2 - max - min) : d / (max + min);
    let h;
    if (max === r) h = (g - b) / d + (g < b ? 6 : 0);
    else if (max === g) h = (b - r) / d + 2;
    else h = (r - g) / d + 4;
    return [h * 60, s, l];
}

function hslToRgb(h, s, l) {
    h = (((h % 360) + 360) % 360) / 360;
    if (s === 0) return [l, l, l];
    const q = l < 0.5 ? l * (1 + s) : l + s - l * s;
    const p = 2 * l - q;
    const f = (t) => {
        if (t < 0) t += 1;
        if (t > 1) t -= 1;
        if (t < 1 / 6) return p + (q - p) * 6 * t;
        if (t < 1 / 2) return q;
        if (t < 2 / 3) return p + (q - p) * (2 / 3 - t) * 6;
        return p;
    };
    return [f(h + 1 / 3), f(h), f(h - 1 / 3)];
}

// WCAG contrast of white text on the given sRGB color (0..1 channels).
function contrastAgainstWhite(r, g, b) {
    const lin = (c) => (c <= 0.04045 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4));
    const L = 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b);
    return 1.05 / (L + 0.05);
}

function toHex(r, g, b) {
    const h = (v) => Math.round(v * 255).toString(16).padStart(2, '0');
    return '#' + h(r) + h(g) + h(b);
}

const savedAccent = storageGet('gogen-accent-color') || '';
if (savedAccent) {
    accentInput.value = savedAccent;
    applyAccentColor(savedAccent);
}

accentInput.addEventListener('input', function () {
    const hex = accentInput.value;
    applyAccentColor(hex);
    storageSet('gogen-accent-color', hex);
});

window.addEventListener('storage', function (e) {
    if (e.key === 'gogen-accent-color') {
        const val = e.newValue || '';
        if (accentInput.value !== val) accentInput.value = val;
        applyAccentColor(val);
    }
});

// === Accent color: reset to theme default ===
document.getElementById('accent-reset-btn').addEventListener('click', function () {
    storageRemove('gogen-accent-color');
    document.documentElement.style.removeProperty('--user-accent');
    document.documentElement.style.removeProperty('--user-accent-bg');
    // Reset picker to the current theme's default accent
    const isLight = document.documentElement.classList.contains('light');
    // Theme default accents — keep in sync with --accent fallbacks in styles.css.
    accentInput.value = isLight ? '#2563eb' : '#7aa2f7';
    accentInput.blur();
});

export function getNotificationPref() {
    return storageGet('gogen_notifications') || 'off';
}

// Persists the notification preference, keeps the settings select in
// sync and requests permission when turning on (the command palette's
// toggle command goes through this too).
export function setNotificationPref(value) {
    storageSet('gogen_notifications', value);
    if (notificationsSelect.value !== value) notificationsSelect.value = value;
    if (value !== 'off') {
        requestNotificationPermission();
    }
}

function requestNotificationPermission() {
    if (!('Notification' in window)) return;
    if (Notification.permission === 'granted') return;
    if (Notification.permission === 'denied') return;
    Notification.requestPermission();
}

/**
 * Send a desktop notification if the user has enabled them.
 * @param {string} title
 * @param {string} [body]
 * @param {string} [tag] - dedup tag (prevents stacking)
 */
export function sendNotification(title, body, tag) {
    const pref = getNotificationPref();
    if (pref === 'off') return;
    if (!('Notification' in window)) return;
    if (Notification.permission !== 'granted') return;

    // "background" mode: only notify when the tab is not focused
    if (pref === 'background' && document.hasFocus()) return;

    try {
        const opts = { tag: tag || 'gogen-notification' };
        if (body) opts.body = body;
        new Notification(title, opts);
    } catch (_) {
        // Service worker or permission issue — silently ignore.
    }
}

// Restore notification permission on load if preference is non-off
if (getNotificationPref() !== 'off') {
    requestNotificationPermission();
}
