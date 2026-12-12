package tui

import (
	"fmt"
	"strconv"
	"strings"

	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/onoff"
)

func contextManagement(mode string) string {
	switch mode {
	case config.ContextManagementAuto, config.ContextManagementCustom:
		return mode
	default:
		return config.ContextManagementManual // legacy files have no mode
	}
}

func (r settingsRow) managedBudget() bool {
	return r.override != "" || r.key == "contextLimit"
}

func (r settingsRow) pinned(c *config.Config) bool {
	if r.key == "contextLimit" {
		return c.ContextLimit > 0
	}
	return hasContextPin(c, r.override)
}

func hasContextPin(c *config.Config, name string) bool {
	for key := range strings.SplitSeq(c.ContextOverrides, ",") {
		if strings.TrimSpace(key) == name {
			return true
		}
	}
	return false
}

// Keep the configured value when unpinning. Only explicit edits change the
// override list; switching modes never copies adaptive budgets into config.
func (r settingsRow) setPin(c *config.Config, pin bool) {
	var keys []string
	for key := range strings.SplitSeq(c.ContextOverrides, ",") {
		key = strings.ToLower(strings.TrimSpace(key))
		if key != "" && key != r.override {
			keys = append(keys, key)
		}
	}
	if pin {
		keys = append(keys, r.override)
	}
	csv := strings.Join(keys, ",")
	if normalized, err := config.NormalizeContextOverrides(csv); err == nil {
		csv = normalized
	}
	c.ContextOverrides = csv
}

func (h *settingsHost) applyContextPolicy(key string, c *config.Config) {
	// A Custom edit changes the value and pin together. Publish them under
	// one manager lock without touching the session's resolved limit.
	h.eachContext(func(s *contextmgr.Settings) {
		s.ContextOverrides = c.ContextOverrides
		switch key {
		case "contextManagement":
			s.ContextManagement = c.ContextManagement
		case "compactThreshold":
			s.CompactThreshold = c.CompactThreshold
		case "compactKeepRecentMessages":
			s.CompactKeepRecentMessages = c.CompactKeepRecentMessages
		case "maxToolResultBytes":
			s.MaxToolResultBytes = c.MaxToolResultBytes
		case "compactReserveTokens":
			s.CompactReserveTokens = c.CompactReserveTokens
		case "smartCompact":
			s.SmartCompact = onoff.Enabled(c.SmartCompact)
		}
	})
	if ws := h.ws(); ws != nil && (key == "contextManagement" || key == "contextOverrides" || key == "maxToolResultBytes") {
		// The executor is shared across models. An inactive manual cap must
		// not truncate a result before the per-model manager receives it.
		ws.Exec.SetMaxToolOutputBytes(c.ToolOutputCap())
	}
}

// The settings panel needs only the current budget. Never tokenize chat
// history, probe the provider, or persist this snapshot while rendering.
func (m *Model) settingsBudget() contextmgr.ContextSnapshot {
	if m.agent != nil && m.agent.Context != nil {
		return m.agent.Context.Snapshot(nil, nil)
	}
	return m.contextStats.Snapshot
}

// Only for display. The editor and the pin action always read the stored
// value, not the budget derived for the currently focused model.
func (m *Model) adaptiveValue(row settingsRow) string {
	if m.agent == nil || m.agent.Context == nil {
		return "auto"
	}
	s := m.agent.Context.EffectiveSettings()
	switch row.key {
	case "contextLimit":
		if !m.settingsBudget().LimitResolved {
			return fmt.Sprintf("provisional: %d", s.ContextLimit)
		}
		return fmt.Sprintf("detected: %d", s.ContextLimit)
	case "compactThreshold":
		return "auto: " + strconv.FormatFloat(s.CompactThreshold, 'f', -1, 64)
	case "compactKeepRecentMessages":
		return "auto: " + strconv.Itoa(s.CompactKeepRecentMessages)
	case "maxToolResultBytes":
		return "auto: " + strconv.Itoa(s.MaxToolResultBytes)
	case "compactReserveTokens":
		return "auto: " + strconv.Itoa(s.CompactReserveTokens)
	case "smartCompact":
		if s.SmartCompact {
			return "auto: on"
		}
		return "auto: off"
	}
	return "auto"
}

func (m *Model) toggleContextPin(idx int) {
	row := settingsTable[idx]
	c := m.settingsRuntimeConfig()
	if !row.managedBudget() || contextManagement(c.ContextManagement) != "custom" {
		return
	}
	if row.key == "contextLimit" {
		if c.ContextLimit > 0 {
			m.commitSetting(idx, "0")
			return
		}
		snap := m.settingsBudget()
		if !snap.LimitResolved || snap.Limit <= 0 {
			m.settingsStatus = "No detected window yet. Enter a limit to pin it."
			return
		}
		m.commitSetting(idx, strconv.Itoa(snap.Limit))
		return
	}
	row.setPin(&c, !row.pinned(&c))
	m.storeSettingsRuntimeConfig(c)
	applySetting(newSettingsHost(m), "contextOverrides", &c)
	m.settingsDirty = true
	m.settingsContextChanged = true
	m.settingsStatus = ""
}

func contextBudgetSummary(s contextmgr.ContextSnapshot) string {
	if s.Limit <= 0 {
		return ""
	}
	if s.LimitResolved && s.ReportedLimit > 0 && s.ReportedLimit != s.Limit {
		note := ""
		if s.Limit > s.ReportedLimit {
			note = "; requests may fail"
		}
		return fmt.Sprintf("Window %d · provider reports %d%s", s.Limit, s.ReportedLimit, note)
	}
	source := singleRow(s.ContextSource)
	if !s.LimitResolved {
		source = "provisional"
	}
	if source != "" {
		source = " (" + source + ")"
	}
	return fmt.Sprintf("Window %d%s · reserve %d", s.Limit, source, s.ReserveTokens)
}

func contextSettingHint(row settingsRow, c *config.Config, s contextmgr.ContextSnapshot) string {
	mode := contextManagement(c.ContextManagement)
	if row.key == "contextManagement" {
		switch mode {
		case "auto":
			return "Detect the window and adapt budgets. Saved pins are ignored."
		case "custom":
			return "Edit to pin a budget; p toggles a pin. Other budgets adapt."
		default:
			return "Use saved budgets, including zeros. Limit 0 detects the window."
		}
	}
	if row.managedBudget() && mode == "auto" {
		return "Managed automatically. Choose Custom to pin a value."
	}
	switch row.key {
	case "contextLimit":
		return "0 detects the window. A positive limit applies across models."
	case "compactThreshold":
		return "Fraction of window before reserve. 0 disables auto-compaction."
	case "compactKeepRecentMessages":
		return "Messages kept after a summary. A large tail may not fit."
	case "maxToolResultBytes":
		return "Bytes per tool result. 0 removes the cap and can fill the window."
	case "compactReserveTokens":
		if s.Limit > 0 && s.ReserveTokens >= s.Limit {
			return "Reserve fills the window. Lower it to leave room for input."
		}
		return "Tokens set aside for replies. 0 leaves no extra headroom."
	case "smartCompact":
		if s.CompactDisabled {
			return "Auto-compaction is off. Set a positive threshold to summarize."
		}
		return "Allow compaction during tool loops, before the next tool runs."
	}
	return ""
}
