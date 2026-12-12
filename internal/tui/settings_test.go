package tui

import (
	"os"
	"runtime"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/projectfile"
	"gogen/internal/server"
)

// settingsFlagKeys are the live feature-flag toggles the web config message
// carries OUTSIDE the runtime-config registry (handleWSFeatureFlags:
// board/subagent/skills/terminal/code_index/review_agent/automations plus the
// two subagent limits). The settings table may use these keys in addition to
// server.RuntimeConfigFieldNames.
var settingsFlagKeys = []string{
	"board", "skills", "terminal", "codeIndex", "reviewAgent",
	"subagent", "automations", "subagentMaxDepth", "subagentMaxConcurrent",
}

// settingsExcluded lists every config option the panel deliberately does not
// expose yet, with the reason. Keeping it here (instead of silently omitting
// rows) makes the drift test fail when a new option lands on either side:
// a covered key must exist in the server registry (no invented settings), and
// every registry key must be covered or listed with a reason.
var settingsExcluded = map[string]string{
	"contextOverrides": "edited via per-budget pin controls, not a raw CSV row",
	// Job notices need per-session hook install/remove near the delivery path
	// (the TUI's hook wrapper is focus-aware); deferred to its own change.
	"jobNotices": "per-session hooks still read the startup config",
	// Board auto-review is a WEB-host feature: the TUI installs no review
	// trigger, so these three values would never be read there.
	"reviewAgentMaxRounds":     "the TUI host installs no review trigger (web only)",
	"reviewAgentModel":         "the TUI host installs no review trigger (web only)",
	"reviewAgentThinkingLevel": "the TUI host installs no review trigger (web only)",
	// Long-form values that need a multi-line editor.
	"systemPrompt":      "prompt template (multi-line editor)",
	"subagentPrompt":    "prompt template (multi-line editor)",
	"boardStartPrompt":  "prompt template (multi-line editor)",
	"boardReviewPrompt": "prompt template (multi-line editor)",
	// LAN status display: startup wiring, no TUI surface yet.
	"statusDisplay":       "LAN status screen (startup wiring)",
	"statusDisplayHost":   "LAN status screen (startup wiring)",
	"statusDisplayToken":  "LAN status screen (startup wiring)",
	"statusDisplaySource": "LAN status screen (startup wiring)",
	// Web-mode only: shown read-only in phase 4.
	"webBind":               "web mode only (read-only group, phase 4)",
	"webAllowedOrigins":     "web mode only (read-only group, phase 4)",
	"webAuthToken":          "web mode only (read-only group, phase 4)",
	"webTLSCertFile":        "web mode only (read-only group, phase 4)",
	"webTLSKeyFile":         "web mode only (read-only group, phase 4)",
	"webMaxActiveSessions":  "web mode only (read-only group, phase 4)",
	"webApprovalHoldSecs":   "web mode only (read-only group, phase 4)",
	"mcp":                   "restart-staged; no TUI MCP lifecycle",
	"mcpToolMode":           "new-session-only; no TUI MCP lifecycle",
	"mcpProbeTimeoutSecs":   "web MCP connection test only",
	"mcpProbeMaxConcurrent": "web MCP connection test only",
}

// TestSettingsTableMatchesServerRegistry is the drift guard between the two
// settings surfaces: the TUI table may not invent a key, and a new server
// option must either get a TUI row or an explicit exclusion with a reason.
func TestSettingsTableMatchesServerRegistry(t *testing.T) {
	valid := make(map[string]bool, len(settingsFlagKeys))
	for _, k := range settingsFlagKeys {
		valid[k] = true
	}
	for _, k := range server.RuntimeConfigFieldNames() {
		valid[k] = true
	}

	covered := make(map[string]bool, len(settingsTable))
	for _, row := range settingsTable {
		if covered[row.key] {
			t.Errorf("duplicate settings row for %q", row.key)
		}
		covered[row.key] = true
		if !valid[row.key] {
			t.Errorf("settings row %q is not a config option or feature flag (invented key?)", row.key)
		}
	}

	for _, key := range server.RuntimeConfigFieldNames() {
		if covered[key] {
			continue
		}
		if _, ok := settingsExcluded[key]; ok {
			continue
		}
		t.Errorf("config option %q has no TUI row and no declared exclusion", key)
	}

	for key := range settingsExcluded {
		if covered[key] {
			t.Errorf("%q now has a settings row; remove its exclusion entry", key)
		}
		if !valid[key] {
			t.Errorf("exclusion %q is not a config option", key)
		}
	}
}

// settingsTestModel builds a Model with a real workspace (production shape:
// run_tui.go wires NewWorkspaceForHost) and a sane terminal size.
func settingsTestModel(t *testing.T) *Model {
	t.Helper()
	m, _ := saveConfigTestModel(t, &config.Config{})
	m.width, m.height = 100, 40
	return m
}

// openSettingsRow opens the panel and parks the cursor on a named row.
func openSettingsRow(t *testing.T, m *Model, key string) int {
	t.Helper()
	idx := settingsRowIndex(key)
	if idx < 0 {
		t.Fatalf("no settings row for %q", key)
	}
	m.openSettings()
	m.settingsCursor = idx
	return idx
}

func TestSettingsModalRenders(t *testing.T) {
	m := settingsTestModel(t)
	m.openSettings()
	plain := stripANSI(m.renderSettingsModal())

	// The list is windowed, so only the groups at the top are on screen at
	// rest.
	for _, want := range []string{"Settings", "Security", "Command safety", "Context", "Tools"} {
		if !strings.Contains(plain, want) {
			t.Errorf("panel missing %q:\n%s", want, plain)
		}
	}
	// Jumping to the end reveals the tail groups (and proves the window
	// follows the cursor).
	m.handleSettingsKey(keyMsg("end"))
	plain = stripANSI(m.renderSettingsModal())
	for _, want := range []string{"Project", "Sessions", "Preserve reasoning"} {
		if !strings.Contains(plain, want) {
			t.Errorf("panel missing %q after end:\n%s", want, plain)
		}
	}
	// The first row is selected and the footer advertises the mouse-equivalent
	// keys.
	if !strings.HasPrefix(plain, "╭") {
		t.Error("panel is not bordered")
	}
	if !strings.Contains(plain, "↑↓ move") {
		t.Error("footer hint missing")
	}
}

// TestSettingsCycleAppliesLive proves a keyboard change reaches BOTH the live
// overlay and the executor (not just the in-memory copy the panel renders).
func TestSettingsCycleAppliesLive(t *testing.T) {
	m := settingsTestModel(t)
	idx := openSettingsRow(t, m, "commandSafety")

	m.handleSettingsKey(keyMsg("right"))
	if got := m.workspace.GetRuntimeConfig().CommandSafetyMode; got != "allowlist" {
		t.Fatalf("overlay = %q, want allowlist", got)
	}
	if !m.settingsDirty {
		t.Fatal("a live change must mark the panel dirty")
	}
	// Cycle back around: allowlist -> off -> blocklist.
	m.handleSettingsKey(keyMsg("right"))
	m.handleSettingsKey(keyMsg("right"))
	if got := m.workspace.GetRuntimeConfig().CommandSafetyMode; got != "blocklist" {
		t.Fatalf("after full cycle overlay = %q, want blocklist", got)
	}
	if m.settingsCursor != idx {
		t.Fatal("cycling must not move the cursor")
	}
}

// TestSettingsCommandOpensPanel pins the entry points: both spellings dispatch
// to the panel, and the command is registered for tab completion.
func TestSettingsCommandOpensPanel(t *testing.T) {
	for _, input := range []string{"/settings", "settings"} {
		t.Run(input, func(t *testing.T) {
			m := settingsTestModel(t)
			handled, quit, _ := m.dispatchCommand(input)
			if !handled || quit {
				t.Fatalf("dispatchCommand(%q) = handled %v, quit %v", input, handled, quit)
			}
			if m.modal != ModalSettings {
				t.Fatalf("dispatchCommand(%q) opened modal %v, want ModalSettings", input, m.modal)
			}
		})
	}

	t.Run("completion", func(t *testing.T) {
		got := agent.SlashCommandCompletions("/set", false, true)
		for _, name := range got {
			if name == "/settings" {
				return
			}
		}
		t.Fatalf("/settings missing from tab completion: %v", got)
	})
}

// TestSettingsFeatureFlagsReachWorkspace pins that the Features group writes
// the SHARED workspace flag store every session reads, not just the config
// overlay the row renders: a toggle that only moved the overlay would display
// "on" while the tools stayed hidden.
func TestSettingsFeatureFlagsReachWorkspace(t *testing.T) {
	cases := []struct {
		key string
		get func(*server.Workspace) bool
	}{
		{"board", (*server.Workspace).GetBoardEnabled},
		{"skills", (*server.Workspace).GetSkillsEnabled},
		{"terminal", (*server.Workspace).GetTerminalEnabled},
		{"codeIndex", (*server.Workspace).GetCodeIndexEnabled},
		{"reviewAgent", (*server.Workspace).GetReviewAgentEnabled},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			m := settingsTestModel(t)
			openSettingsRow(t, m, tc.key)
			// Every flag row starts "off"; one step right turns it on.
			m.handleSettingsKey(keyMsg("right"))
			if !tc.get(m.workspace) {
				t.Fatalf("%s did not reach the workspace flag store", tc.key)
			}
			m.handleSettingsKey(keyMsg("left"))
			if tc.get(m.workspace) {
				t.Fatalf("%s did not turn back off in the workspace flag store", tc.key)
			}
		})
	}
}

// TestSettingsLiveTargets pins that a commit reaches the LIVE target, not just
// the config overlay the row renders: emptying applySetting must fail here.
// (The feature flags have their own test; these are the remaining apply
// families — the executor and the per-session context manager.)
func TestSettingsLiveTargets(t *testing.T) {
	t.Run("executor approval", func(t *testing.T) {
		m := settingsTestModel(t)
		openSettingsRow(t, m, "deleteApproval")
		m.handleSettingsKey(keyMsg("right")) // required -> off
		if m.workspace.Exec.DeleteApprovalRequired() {
			t.Fatal("delete approval still required after selecting off")
		}
		m.handleSettingsKey(keyMsg("left")) // back to required
		if !m.workspace.Exec.DeleteApprovalRequired() {
			t.Fatal("delete approval not restored after selecting required")
		}
	})

	t.Run("executor command approval", func(t *testing.T) {
		m := settingsTestModel(t)
		openSettingsRow(t, m, "commandApproval")
		m.handleSettingsKey(keyMsg("right")) // required -> off
		if m.workspace.Exec.CommandApprovalRequired() {
			t.Fatal("command approval still required after selecting off")
		}
	})

	t.Run("context manager", func(t *testing.T) {
		m := settingsTestModel(t)
		openSettingsRow(t, m, "contextLimit")
		m.beginSettingsEdit(m.settingsCursor)
		m.handleSettingsKey(keyMsg("ctrl+u"))
		for _, r := range "12345" {
			m.handleSettingsKey(keyMsg(string(r)))
		}
		m.handleSettingsKey(keyMsg("enter"))
		if got := m.agent.Context.SettingsSnapshot().ContextLimit; got != 12345 {
			t.Fatalf("context manager limit = %d, want 12345 (applySetting did not sweep)", got)
		}
	})
}

// TestDirPropagatesToWorkspace pins that /dir keeps the host state in step: the
// workspace working dir is what new sessions (/open) seed from and what both
// persistence paths resolve their config file from, so it must follow the
// focused agent — it used to keep the directory you left, which made the panel
// save into the previous project.
func TestDirPropagatesToWorkspace(t *testing.T) {
	m := settingsTestModel(t)
	newDir := t.TempDir()

	handled, quit, _ := m.dispatchCommand("dir " + newDir)
	if !handled || quit {
		t.Fatalf("dir dispatch = handled %v, quit %v", handled, quit)
	}
	if got := m.agent.WorkingDir; got != newDir {
		t.Fatalf("agent working dir = %q, want %q", got, newDir)
	}
	if got := m.workspace.GetWorkingDir(); got != newDir {
		t.Fatalf("workspace working dir = %q, want %q (new sessions and config saves use it)", got, newDir)
	}
	if ix := m.workspace.CodeIndex(); ix != nil {
		if got := ix.Dir(); got != newDir {
			t.Fatalf("shared code index dir = %q, want %q", got, newDir)
		}
	}
}

// TestSettingsSecretRow pins the secret contract end to end: the stored key is
// never rendered nor seeded into the editor, a blank commit keeps it, and a
// typed key is actually written (0600) even though the file stored none.
func TestSettingsSecretRow(t *testing.T) {
	newModel := func(t *testing.T) (*Model, string) {
		t.Helper()
		m, dir := saveConfigTestModel(t, &config.Config{})
		m.width, m.height = 100, 40
		// A stored key, in the file and in the live overlay the rows read.
		m.workspace.PersistConfig(&config.Config{WebSearchAPIKey: "sk-stored"}, true)
		rt := m.workspace.GetRuntimeConfig()
		rt.WebSearchAPIKey = "sk-stored"
		m.workspace.SetRuntimeConfig(rt)
		return m, dir
	}

	t.Run("stored key is never emitted", func(t *testing.T) {
		m, _ := newModel(t)
		openSettingsRow(t, m, "webSearchApiKey")
		if raw := m.renderSettingsModal(); strings.Contains(raw, "sk-stored") {
			t.Fatal("the stored key appears in the rendered panel")
		}
		m.beginSettingsEdit(m.settingsCursor)
		if len(m.settingsEdit.buf) != 0 {
			t.Fatal("the editor was seeded with the stored key")
		}
		for _, r := range "sk-new" {
			m.handleSettingsKey(keyMsg(string(r)))
		}
		if raw := m.renderSettingsModal(); strings.Contains(raw, "sk-new") {
			t.Fatal("the typed key is painted in plaintext while editing")
		}
	})

	t.Run("blank commit keeps the stored key", func(t *testing.T) {
		m, _ := newModel(t)
		idx := openSettingsRow(t, m, "webSearchApiKey")
		m.beginSettingsEdit(idx)
		m.handleSettingsKey(keyMsg("enter")) // empty buffer
		if got := m.workspace.GetRuntimeConfig().WebSearchAPIKey; got != "sk-stored" {
			t.Fatalf("blank commit changed the key to %q", got)
		}
		if m.settingsEdit != nil {
			t.Fatal("a blank secret commit must close the editor")
		}
	})

	t.Run("typed key is persisted as a secret", func(t *testing.T) {
		m, dir := newModel(t)
		idx := openSettingsRow(t, m, "webSearchApiKey")
		m.beginSettingsEdit(idx)
		for _, r := range "sk-typed" {
			m.handleSettingsKey(keyMsg(string(r)))
		}
		m.handleSettingsKey(keyMsg("enter"))
		m.handleSettingsKey(keyMsg("s")) // save

		path := projectfile.DefaultSavePath(dir)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if !strings.Contains(string(body), "sk-typed") {
			t.Fatalf("typed key was not written (the file stored no key before the edit):\n%s", body)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		// 0600 is POSIX-only: Windows reports 0666 for any writable file, so
		// the key actually landing in the file is pinned on the content above
		// and the mode only where it means something.
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 600 (it now stores a secret)", info.Mode().Perm())
		}
	})
}

func TestSettingsEditTextRow(t *testing.T) {
	m := settingsTestModel(t)
	openSettingsRow(t, m, "testCommand")

	m.handleSettingsKey(keyMsg("enter")) // opens the editor on a text row
	if m.settingsEdit == nil {
		t.Fatal("enter on a text row must open the editor")
	}
	for _, r := range "make test" {
		m.handleSettingsKey(keyMsg(string(r)))
	}
	m.handleSettingsKey(keyMsg("enter"))
	if m.settingsEdit != nil {
		t.Fatal("enter must close the editor after a successful commit")
	}
	if got := m.workspace.GetRuntimeConfig().TestCommand; got != "make test" {
		t.Fatalf("TestCommand = %q, want %q", got, "make test")
	}
}

// TestSettingsEditRejectsInvalidInput pins the validation path: an
// out-of-range int keeps the editor open and never writes the overlay.
func TestSettingsEditRejectsInvalidInput(t *testing.T) {
	m := settingsTestModel(t)
	openSettingsRow(t, m, "contextLimit")
	before := m.workspace.GetRuntimeConfig().ContextLimit

	m.handleSettingsKey(keyMsg("enter"))
	m.handleSettingsKey(keyMsg("ctrl+u"))
	for _, r := range "999999999" { // above the row's max
		m.handleSettingsKey(keyMsg(string(r)))
	}
	m.handleSettingsKey(keyMsg("enter"))

	if m.settingsEdit == nil {
		t.Fatal("an invalid value must keep the editor open")
	}
	if got := m.workspace.GetRuntimeConfig().ContextLimit; got != before {
		t.Fatalf("invalid input wrote the overlay: %d", got)
	}
	if m.settingsStatus == "" {
		t.Fatal("invalid input must explain itself")
	}
	// esc restores browsing without touching the value.
	m.handleSettingsKey(keyMsg("esc"))
	if m.settingsEdit != nil {
		t.Fatal("esc must close the editor")
	}
}

// TestSettingsModalMouse clicks a value chip and selects a row, using the same
// origin/coordinate recovery the handler uses (the models-modal pattern).
func TestSettingsModalMouse(t *testing.T) {
	m := settingsTestModel(t)
	openSettingsRow(t, m, "commandSafety")

	modal := m.renderSettingsModal()
	ox := (m.width - blockWidth(modal)) / 2
	oy := (m.height - lipgloss.Height(modal)) / 2

	_, rowAt, spans := m.settingsContent()
	rowY, chipSpans := -1, []settingsSpan(nil)
	for y, idx := range rowAt {
		if idx == m.settingsCursor {
			rowY, chipSpans = y, spans[idx]
		}
	}
	if rowY < 0 || len(chipSpans) < 2 {
		t.Fatalf("commandSafety row/spans not found (rowY=%d spans=%d)", rowY, len(chipSpans))
	}

	// Click the second chip ("allowlist").
	chip := chipSpans[1]
	if !m.handleSettingsMouse(mouseEvent{
		x: ox + 3 + chip.x0, y: oy + 1 + rowY, button: tea.MouseLeft, kind: mousePress,
	}) {
		t.Fatal("chip click not consumed")
	}
	if got := m.workspace.GetRuntimeConfig().CommandSafetyMode; got != "allowlist" {
		t.Fatalf("chip click applied %q, want allowlist", got)
	}

	// Click another row's body: the cursor moves there.
	var otherY, otherIdx = -1, -1
	for y, idx := range rowAt {
		if idx == settingsRowIndex("webSearch") {
			otherY, otherIdx = y, idx
		}
	}
	if otherY < 0 {
		t.Fatal("webSearch row not rendered")
	}
	m.handleSettingsMouse(mouseEvent{x: ox + 3 + settingsValueX, y: oy + 1 + otherY, button: tea.MouseLeft, kind: mousePress})
	if m.settingsCursor != otherIdx {
		t.Fatalf("row click moved cursor to %d, want %d", m.settingsCursor, otherIdx)
	}

	// A click outside the box falls through (so selection still works).
	if m.handleSettingsMouse(mouseEvent{x: 0, y: 0, button: tea.MouseLeft, kind: mousePress}) {
		t.Fatal("click outside the box was consumed")
	}
	// Releases are never consumed (the modal gate forwards them so a drag can
	// finalize).
	if m.handleSettingsMouse(mouseEvent{x: ox + 5, y: oy + 1 + rowY, button: tea.MouseLeft, kind: mouseRelease}) {
		t.Fatal("release must never be consumed")
	}
}

// TestSettingsWheelScrolls proves the wheel scrolls the panel and is consumed
// (it must never reach the covered chat).
func TestSettingsWheelScrolls(t *testing.T) {
	m := settingsTestModel(t)
	m.height = 20 // short enough that the list overflows
	m.openSettings()

	modal := m.renderSettingsModal()
	ox := (m.width - blockWidth(modal)) / 2
	oy := (m.height - lipgloss.Height(modal)) / 2

	if !m.handleSettingsMouse(mouseEvent{x: ox + 5, y: oy + 3, button: tea.MouseWheelDown, kind: mouseWheelEvent}) {
		t.Fatal("wheel over the panel must be consumed")
	}
	if m.settingsScroll == 0 {
		t.Fatal("wheel did not scroll the row window")
	}
}

// TestSettingsStatusLineSurvivesOverflow pins the row budget: when a mid-list
// cursor shows BOTH overflow indicators, the status line ("Saved", validation
// hints) must still be the last content row. Reserving one cell too few let
// clampModalRows replace it with its "⋯ more lines" placeholder, so every
// feedback message silently disappeared.
func TestSettingsStatusLineSurvivesOverflow(t *testing.T) {
	m := settingsTestModel(t)
	m.width, m.height = 100, 30
	m.openSettings()
	// Park the cursor near the END so the window scrolls under any plausible
	// row budget: both the "↑" and "↓" indicators are then rendered, which is
	// the geometry that pushed the status line out of the box.
	m.settingsCursor = len(settingsTable) - 5
	m.renderSettingsModal()
	rows := settingsDisplayRows()
	if m.settingsScroll == 0 || m.settingsScroll+m.settingsVisibleRows() >= len(rows) {
		t.Fatalf("cursor %d did not produce a mid-list window (scroll %d, visible %d of %d)",
			m.settingsCursor, m.settingsScroll, m.settingsVisibleRows(), len(rows))
	}

	m.handleSettingsKey(keyMsg("s")) // an explicit save sets the status
	plain := stripANSI(m.renderSettingsModal())
	if !strings.Contains(plain, "Saved") {
		t.Fatalf("status line lost to the row clamp:\n%s", plain)
	}
	if strings.Contains(plain, "terminal too short") {
		t.Fatalf("the panel overflowed its own budget:\n%s", plain)
	}
}

// TestSettingsDisplayRowsKeepsUnknownGroupRows pins the fallback renderer for a
// row whose group is missing from settingsGroupOrder: every such row must stay
// visible (the cursor walks table indices, so an unrendered row is unreachable
// — the exact failure the fallback exists to prevent).
func TestSettingsDisplayRowsKeepsUnknownGroupRows(t *testing.T) {
	orig := settingsTable
	defer func() { settingsTable = orig }()

	extra := []settingsRow{
		{key: "futureSettingA", group: "Bogus", label: "Future A", kind: settingsText,
			get: func(*config.Config) string { return "" }, set: func(*config.Config, string) {}},
		{key: "futureSettingB", group: "Bogus", label: "Future B", kind: settingsText,
			get: func(*config.Config) string { return "" }, set: func(*config.Config, string) {}},
	}
	settingsTable = append(append([]settingsRow(nil), orig...), extra...)

	rows := settingsDisplayRows()
	seen := make(map[int]bool, len(settingsTable))
	headers := 0
	for _, r := range rows {
		if r.rowIdx >= 0 {
			seen[r.rowIdx] = true
			continue
		}
		if strings.Contains(r.text, "Bogus") {
			headers++
		}
	}
	for i := range settingsTable {
		if !seen[i] {
			t.Fatalf("row %q (index %d, group %q) is never rendered", settingsTable[i].key, i, settingsTable[i].group)
		}
	}
	if headers != 1 {
		t.Fatalf("unknown group rendered %d headers, want 1", headers)
	}
}

// TestSettingsModalFitsSmallTerminal pins the layout guard: the panel must not
// overflow an 80x20 terminal (the inline renderer desyncs on an oversized
// frame).
func TestSettingsModalFitsSmallTerminal(t *testing.T) {
	m := settingsTestModel(t)
	m.width, m.height = 80, 20
	m.openSettings()

	modal := m.renderSettingsModal()
	if w, h := frameDims(modal); w > 80 || h > 20 {
		t.Fatalf("settings modal %dx%d exceeds 80x20", w, h)
	}
	overlay := renderModalOverlay(modal, m.width, m.height)
	if w, h := frameDims(overlay); w != 80 || h != 20 {
		t.Fatalf("overlay %dx%d, want exactly 80x20", w, h)
	}
}
