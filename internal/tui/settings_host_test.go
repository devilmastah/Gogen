package tui

import (
	"context"
	"testing"

	"gogen/internal/agent"
	"gogen/internal/config"
)

// Phase 3 host-wiring tests: the rows whose apply reaches a HOST resource (the
// subagent spawner, the automation scheduler, the shared code-index watch)
// rather than only a config field or an agent setter. Each one would pass with
// the row present but the host wiring missing, so they assert the resource.

// TestSettingsSubagentLiveToggle pins the enable/disable contract: enabling
// installs ONE host spawner on the workspace and on every live agent (the tool
// gate needs a non-nil spawner, not just the flag); disabling clears only the
// flag, so children already running keep their host.
func TestSettingsSubagentLiveToggle(t *testing.T) {
	m := settingsTestModel(t)
	if m.workspace.GetSubagentEnabled() {
		t.Fatal("precondition: subagents enabled at start")
	}
	if m.agent.SubagentSpawner() != nil {
		t.Fatal("precondition: a spawner is already installed")
	}
	if _, ok := m.agent.AllowedToolNames()["subagent"]; ok {
		t.Fatal("precondition: the subagent tool is exposed with no spawner")
	}

	openSettingsRow(t, m, "subagent")
	m.handleSettingsKey(keyMsg("right")) // off -> on

	if !m.workspace.GetSubagentEnabled() {
		t.Fatal("the subagent flag did not reach the workspace store")
	}
	if m.spawner == nil {
		t.Fatal("enabling subagents did not install the host spawner")
	}
	if got := m.agent.SubagentSpawner(); got == nil {
		t.Fatal("the focused agent did not receive the spawner")
	} else if got != agent.SubagentSpawner(m.spawner) {
		t.Fatal("the focused agent received a different spawner (two hosts would split the child registry)")
	}
	if m.workspace.GetSubagentSpawner() == nil {
		t.Fatal("the workspace did not receive the spawner (sessions created later would lack the tool)")
	}
	if _, ok := m.agent.AllowedToolNames()["subagent"]; !ok {
		t.Fatal("the subagent tool is still hidden after enabling")
	}

	m.handleSettingsKey(keyMsg("left")) // on -> off
	if m.workspace.GetSubagentEnabled() {
		t.Fatal("the subagent flag did not clear")
	}
	if m.agent.SubagentSpawner() == nil {
		t.Fatal("disabling tore down the spawner: in-flight children would lose their host")
	}
	if _, ok := m.agent.AllowedToolNames()["subagent"]; ok {
		t.Fatal("the subagent tool is still exposed after disabling")
	}
}

// TestSettingsSubagentConfigReachesSpawner pins the live-config accessor: a
// subagent_model / thinking-level change must reach the NEXT spawn, which reads
// the spawner's config, not a startup snapshot.
func TestSettingsSubagentConfigReachesSpawner(t *testing.T) {
	m := settingsTestModel(t)
	openSettingsRow(t, m, "subagent")
	m.handleSettingsKey(keyMsg("right")) // install the spawner
	if m.spawner == nil {
		t.Fatal("spawner not installed")
	}

	openSettingsRow(t, m, "subagentModel")
	m.handleSettingsKey(keyMsg("enter"))
	for _, r := range "child-model" {
		m.handleSettingsKey(keyMsg(string(r)))
	}
	m.handleSettingsKey(keyMsg("enter"))

	if got := m.spawner.childConfig().SubagentModel; got != "child-model" {
		t.Fatalf("spawner config SubagentModel = %q, want %q (children would seed from the startup snapshot)", got, "child-model")
	}

	openSettingsRow(t, m, "subagentThinkingLevel")
	m.handleSettingsKey(keyMsg("right")) // inherit -> low
	if got := m.spawner.childConfig().SubagentThinkingLevel; got != "low" {
		t.Fatalf("spawner config SubagentThinkingLevel = %q, want low", got)
	}
}

// TestSettingsAutomationsLiveToggle pins the host scheduler: the flag alone is
// read only at startup, so the toggle must drive the host handle as well.
func TestSettingsAutomationsLiveToggle(t *testing.T) {
	m := settingsTestModel(t)
	started, stopped := 0, 0
	m.automations = &automationHost{start: func(_ context.Context, enabled bool) func() {
		if !enabled {
			t.Error("scheduler starter called with enabled=false")
		}
		started++
		return func() { stopped++ }
	}}

	openSettingsRow(t, m, "automations")
	m.handleSettingsKey(keyMsg("right")) // off -> on
	if started != 1 {
		t.Fatalf("scheduler starts = %d, want 1", started)
	}
	if !m.workspace.GetAutomationsEnabled() {
		t.Fatal("the automations flag did not reach the workspace store")
	}

	m.handleSettingsKey(keyMsg("right")) // on -> off
	if stopped != 1 {
		t.Fatalf("scheduler stops = %d, want 1", stopped)
	}
	if m.workspace.GetAutomationsEnabled() {
		t.Fatal("the automations flag did not clear")
	}

	// Idempotent: enabling twice keeps ONE scheduler (the host must not stack
	// them when the panel is toggled repeatedly).
	m.automations.Sync(true)
	m.automations.Sync(true)
	if started != 2 {
		t.Fatalf("scheduler starts after re-enable = %d, want 2", started)
	}
}

// TestSettingsJoinQueuedAffectsTheDrain pins the steering drain's SOURCE, not
// just the flag: with join_queued on, a run of user items drains as ONE turn;
// with it off, the drain takes one item at a time. The drain used to read the
// startup config, so a panel toggle changed nothing at runtime.
func TestSettingsJoinQueuedAffectsTheDrain(t *testing.T) {
	m, _ := saveConfigTestModel(t, &config.Config{})
	m.lives = newLiveSessions(m.agent)
	m.ctx = context.Background()
	m.viewport.Width = 200
	s := m.focusedSession()
	if s == nil {
		t.Fatal("no focused session")
	}

	openSettingsRow(t, m, "joinQueued")
	m.handleSettingsKey(keyMsg("right")) // off -> on

	s.steerQ = testQueue(userItem("u1", "first"), userItem("u2", "second"))
	if cmd := m.drainSessionQueue(s); cmd == nil {
		t.Fatal("drain started nothing")
	}
	if s.steerQ.Len() != 0 {
		t.Fatalf("join_queued on: %d items left, want 0 (both ride one turn)", s.steerQ.Len())
	}

	// The returned command is never executed here: reset the turn gate by hand.
	s.streaming = false
	m.streaming = false
	openSettingsRow(t, m, "joinQueued")
	m.handleSettingsKey(keyMsg("right")) // on -> off

	s.steerQ = testQueue(userItem("u3", "third"), userItem("u4", "fourth"))
	if cmd := m.drainSessionQueue(s); cmd == nil {
		t.Fatal("drain started nothing after disabling join_queued")
	}
	if s.steerQ.Len() != 1 {
		t.Fatalf("join_queued off: %d items left, want 1 (one turn per item)", s.steerQ.Len())
	}
}

// TestSettingsBoardItemLimitLive pins the board cap push: the shared manager
// must carry the new value immediately (the apply used to be server-internal).
func TestSettingsBoardItemLimitLive(t *testing.T) {
	m := settingsTestModel(t)
	openSettingsRow(t, m, "board")
	m.handleSettingsKey(keyMsg("right")) // board on (creates the shared manager)
	if m.workspace.GetBoardManager() == nil {
		t.Fatal("enabling the board created no manager")
	}

	openSettingsRow(t, m, "boardMaxItems")
	m.beginSettingsEdit(m.settingsCursor)
	m.handleSettingsKey(keyMsg("ctrl+u"))
	for _, r := range "7" {
		m.handleSettingsKey(keyMsg(string(r)))
	}
	m.handleSettingsKey(keyMsg("enter"))

	if got := m.workspace.GetBoardManager().MaxItems(); got != 7 {
		t.Fatalf("board manager cap = %d, want 7 (apply did not push to the shared manager)", got)
	}
}

// TestSettingsCodeIndexWatchLive pins the watch restart: the Index group's
// provider/watch rows must re-arm the filesystem watch, like the web registry's
// applyLive does.
func TestSettingsCodeIndexWatchLive(t *testing.T) {
	m := settingsTestModel(t)
	calls := 0
	m.workspace.SetCodeIndexWatchSync(func() { calls++ })

	openSettingsRow(t, m, "codeIndexProvider")
	m.handleSettingsKey(keyMsg("enter"))
	for _, r := range "embed" {
		m.handleSettingsKey(keyMsg(string(r)))
	}
	m.handleSettingsKey(keyMsg("enter"))
	if calls == 0 {
		t.Fatal("changing the embedding provider did not restart the index watch")
	}

	before := calls
	openSettingsRow(t, m, "codeIndexWatch")
	m.handleSettingsKey(keyMsg("right")) // off -> on
	if calls <= before {
		t.Fatal("toggling code_index_watch did not restart the index watch")
	}
}

// Compile-time guard: the spawner the panel installs must satisfy the
// continuable contract, or the TUI silently loses run_in_background and the
// control tools (the same assertion lives in subagent.go).
var _ agent.ContinuableSubagentSpawner = (*tuiSubagentSpawner)(nil)

// The settings table must not silently lose a phase-3 row if someone trims it.
func TestPhase3RowsPresent(t *testing.T) {
	for _, key := range []string{
		"subagent", "subagentMaxDepth", "subagentMaxConcurrent",
		"subagentModel", "subagentThinkingLevel", "automations",
		"boardMaxItems", "joinQueued",
		"codeIndexProvider", "codeIndexModel", "codeIndexChunkLines",
		"codeIndexChunkOverlap", "codeIndexWatch", "codeIndexRerank",
		"codeIndexRerankProvider", "codeIndexRerankModel",
	} {
		if settingsRowIndex(key) < 0 {
			t.Errorf("phase-3 settings row %q is missing", key)
		}
	}
}
