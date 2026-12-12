package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/projectfile"
	"gogen/internal/server"
)

type tuiWindowProvider struct {
	fakeStreamProvider
	window int
}

func (p *tuiWindowProvider) ContextWindow(context.Context) (int, string, error) {
	return p.window, "runtime", nil
}

func contextPolicyModel(t *testing.T, cfg config.Config) (*Model, *tuiWindowProvider) {
	t.Helper()
	p := &tuiWindowProvider{window: 65536}
	exec := agent.NewExecutor(t.TempDir())
	newAgent := func() *agent.Agent {
		return agent.NewAgent(p, exec, contextmgr.NewManager(p, contextmgr.SettingsFromConfig(&cfg)))
	}
	a := newAgent()
	m := &Model{
		agent: a, cfg: &cfg, workspace: server.NewWorkspaceForHost(a, &cfg),
		lives: newLiveSessions(a), viewport: NewViewport(80, 20), width: 80, height: 20,
	}
	m.lives.sessions = append(m.lives.sessions, &liveSession{id: "s2", agent: newAgent()})
	return m, p
}

func TestTUIContextPolicyPinAndReload(t *testing.T) {
	m, p := contextPolicyModel(t, config.Config{ContextManagement: "custom"})
	openSettingsRow(t, m, "contextLimit")
	m.handleSettingsKey(keyMsg("p"))
	if m.settingsDirty || !strings.Contains(stripANSI(m.renderSettingsModal()), "provisional") {
		t.Fatal("a provisional window must be labelled and cannot be pinned with p")
	}
	m.agent.Context.EnsureContextLimit(t.Context())
	m.handleSettingsKey(keyMsg("s"))
	load := func() projectfile.FileConfig {
		t.Helper()
		pf, err := projectfile.Load(projectfile.DefaultSavePath(m.agent.WorkingDir))
		if err != nil {
			t.Fatal(err)
		}
		return pf.Config
	}
	if c := load(); c.ContextLimit != 0 || c.ContextOverrides == nil || *c.ContextOverrides != "" {
		t.Fatal("saving an unpinned window must not persist detected budgets")
	}
	m.handleSettingsKey(keyMsg("p"))
	p.window = 32768
	m.eachLiveAgent(func(a *agent.Agent) {
		a.Context.RefreshAfterModelChange(t.Context())
		if got := a.Context.SettingsSnapshot().ContextLimit; got != 65536 {
			t.Fatalf("pinning the detected value did not survive model change: %d", got)
		}
	})
	if text := stripANSI(m.renderSettingsModal()); !strings.Contains(text, "provider reports 32768") {
		t.Fatalf("missing discrepancy in settings:\n%s", text)
	}
	m.dispatchCommand("/context")
	out := stripANSI(strings.Join(m.chatLines, "\n"))
	for _, want := range []string{"Management: custom", "65536", "manual", "reserved", "estimate", "Compact:"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in /context: %s", want, out)
		}
	}
	if strings.Contains(out, "32768") {
		t.Fatalf("override discrepancy belongs only in settings: %s", out)
	}
	m.commitSetting(settingsRowIndex("smartCompact"), "off")
	m.commitSetting(settingsRowIndex("compactThreshold"), "0")
	m.handleSettingsKey(keyMsg("s"))
	c := load()
	if c.ContextLimit != 65536 || c.ContextManagement != "custom" || c.ContextOverrides == nil ||
		*c.ContextOverrides != "compact_threshold,smart_compact" || c.CompactThreshold == nil || *c.CompactThreshold != 0 || c.SmartCompact != "off" {
		t.Fatal("explicit limit, zero threshold and smart compact pins did not round-trip")
	}
	m.handleSettingsKey(keyMsg("p"))
	m.agent.Context.EnsureContextLimit(t.Context())
	if m.settingsRuntimeConfig().ContextLimit != 0 || m.agent.Context.ContextLimit() != 32768 {
		t.Fatal("clearing the pin did not restore detection")
	}
}

func TestTUIContextPolicyModes(t *testing.T) {
	m, _ := contextPolicyModel(t, config.Config{ContextLimit: 131072})
	mode := openSettingsRow(t, m, "contextManagement")
	if !strings.Contains(stripANSI(m.renderSettingsModal()), "[manual]") || m.settingsRuntimeConfig().ContextManagement != "" {
		t.Fatal("legacy mode should display Manual without writing it")
	}
	m.dispatchCommand("/smartcompact on")
	if !m.agent.Context.SmartCompact() || m.settingsRuntimeConfig().ContextOverrides != "" {
		t.Fatal("a legacy edit must not create a Custom pin")
	}
	m.dispatchCommand("/smartcompact off")
	m.handleSettingsKey(keyMsg("right"))
	m.eachLiveAgent(func(a *agent.Agent) {
		a.Context.EnsureContextLimit(t.Context())
		s := a.Context.EffectiveSettings()
		if s.ContextManagement != "auto" || s.ContextLimit != 65536 || s.CompactThreshold == 0 {
			t.Fatalf("Auto did not ignore the configured budgets: %+v", s)
		}
	})
	openSettingsRow(t, m, "contextLimit")
	m.handleSettingsKey(keyMsg("enter"))
	m.handleSettingsKey(keyMsg("right"))
	m.dispatchCommand("/smartcompact off")
	if c := m.settingsRuntimeConfig(); c.ContextLimit != 131072 || c.SmartCompact != "off" || m.settingsEdit != nil ||
		!strings.Contains(strings.Join(m.chatLines, "\n"), "Choose Custom") {
		t.Fatal("Auto allowed a hidden budget edit")
	}
	m.commitSetting(mode, "custom")
	m.dispatchCommand("/smartcompact off")
	if c := m.settingsRuntimeConfig(); c.ContextOverrides != "smart_compact" || c.SmartCompact != "off" {
		t.Fatal("explicit /smartcompact did not pin the custom setting")
	}
	for _, key := range []string{"compactThreshold", "compactKeepRecentMessages", "maxToolResultBytes", "compactReserveTokens"} {
		openSettingsRow(t, m, key)
		m.handleSettingsKey(keyMsg("p"))
	}
	const all = "compact_threshold,compact_keep_recent_messages,max_tool_result_bytes,compact_reserve_tokens,smart_compact"
	m.eachLiveAgent(func(a *agent.Agent) {
		s := a.Context.EffectiveSettings()
		if s.ContextOverrides != all || s.ContextLimit != 131072 || s.CompactThreshold != 0 ||
			s.CompactKeepRecentMessages != 0 || s.MaxToolResultBytes != 0 || s.CompactReserveTokens != 0 || s.SmartCompact {
			t.Fatalf("Custom did not honor explicit zero pins: %+v", s)
		}
	})
	m.commitSetting(mode, "auto")
	if m.settingsRuntimeConfig().ContextOverrides != all || m.agent.Context.EffectiveSettings().CompactReserveTokens == 0 {
		t.Fatal("Auto must ignore pins without losing them")
	}
	m.commitSetting(mode, "custom")
	if !m.agent.Context.Snapshot(nil, nil).CompactDisabled || m.agent.Context.ContextLimit() != 131072 {
		t.Fatal("returning to Custom did not reactivate saved pins")
	}
}

func TestTUIContextPolicyMousePin(t *testing.T) {
	m, _ := contextPolicyModel(t, config.Config{ContextManagement: "custom", CompactReserveTokens: 777})
	idx := openSettingsRow(t, m, "compactReserveTokens")
	for _, pin := range []bool{true, false} {
		_, rows, spans := m.settingsContent()
		if len(spans[idx]) != 1 || !spans[idx][0].pin {
			t.Fatal("missing clickable pin")
		}
		ox, oy := settingsOrigin(m)
		m.handleSettingsMouse(mouseEvent{
			x: ox + 3 + spans[idx][0].x0, y: oy + 1 + settingsRowY(rows, idx),
			button: tea.MouseLeft, kind: mousePress,
		})
		s := m.agent.Context.EffectiveSettings()
		if (s.CompactReserveTokens == 777) != pin || m.settingsRuntimeConfig().CompactReserveTokens != 777 || m.settingsEdit != nil {
			t.Fatalf("pin=%t: unexpected effective reserve %d or stored value changed", pin, s.CompactReserveTokens)
		}
	}
	m.handleSettingsKey(keyMsg("s"))
	if _, cmd := m.handleSettingsKey(keyMsg("esc")); cmd == nil {
		t.Fatal("closing after an explicit save must refresh the status bar")
	}
}
