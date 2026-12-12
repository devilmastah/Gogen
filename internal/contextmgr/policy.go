package contextmgr

import (
	"fmt"
	"strings"
	"time"
)

// A working budget, not a claim about the server. Never persist this as a
// detected model limit or carry it over to another provider.
const provisionalWindow = 16 * 1024

func (m *Manager) pinnedLocked() bool {
	return m.Settings.ContextManagement != "auto" && m.configuredLimit > 0
}

func (m *Manager) adaptiveLocked() bool {
	return m.Settings.ContextManagement == "auto" || m.Settings.ContextManagement == "custom"
}

func (m *Manager) applyReportedLimitLocked() {
	if m.selfHosted && m.adaptiveLocked() && (m.limitSource == "catalog" || m.limitSource == "registry") {
		// Keep the advertised ceiling for diagnostics and budgeting, but
		// never persist it as a confirmed window or an explicit setting.
		m.Settings.ContextLimit = 0
		m.limitResolved = false
		return
	}
	m.Settings.ContextLimit = m.reportedLimit
	m.limitResolved = m.limitSource != "registry"
}

func (m *Manager) resetLimitLocked() {
	m.limitEpoch++
	m.lastLimitAttempt = time.Time{}
	m.recheckedAfterLoad = false
	m.reportedLimit = 0
	m.selfHosted = false
	m.Settings.ContextLimit = 0
	m.limitSource = "fallback"
	m.limitResolved = m.pinnedLocked()
	if m.limitResolved {
		m.Settings.ContextLimit = m.configuredLimit
		m.limitSource = "manual"
	}
}

// SetConfiguredLimit records an explicit edit even if the value happens to
// match the detected window. A change to an unrelated field must not do this.
func (m *Manager) SetConfiguredLimit(limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.configuredLimit = max(0, limit)
	if m.Settings.ContextManagement == "auto" {
		return
	}
	reported := m.reportedLimit
	m.resetLimitLocked()
	m.reportedLimit = reported
}

// NoteInference makes one early retry possible when the first successful
// inference loaded a previously idle model (notably Ollama /api/ps).
func (m *Manager) NoteInference() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.recheckedAfterLoad && (!m.limitResolved || m.limitSource == "catalog" || m.limitSource == "restored") {
		m.lastLimitAttempt = time.Time{}
		m.recheckedAfterLoad = true
	}
}

// BudgetLimit includes the provisional window while detection is pending.
func (m *Manager) BudgetLimit() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.budgetLimitLocked()
}

func (m *Manager) budgetLimitLocked() int {
	if m.Settings.ContextLimit > 0 {
		return m.Settings.ContextLimit
	}
	if m.selfHosted && m.reportedLimit > 0 {
		return min(provisionalWindow, m.reportedLimit)
	}
	return provisionalWindow
}

// RequestLimit is the largest estimated input that leaves the requested
// reply reserve. Impossible manual budgets fail closed at preflight.
func (m *Manager) RequestLimit() int {
	s := m.EffectiveSettings()
	return max(1, s.ContextLimit-s.CompactReserveTokens)
}

// EffectiveSettings returns a derived copy. Never feed these values back
// into the settings editor or treat them as explicit user overrides.
func (m *Manager) EffectiveSettings() Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveLocked()
}

func (m *Manager) effectiveLocked() Settings {
	s := m.Settings
	window := m.budgetLimitLocked()
	s.ContextLimit = window
	if !m.adaptiveLocked() {
		return s // including older configs without a management mode
	}
	pinned := func(key string) bool {
		return s.ContextManagement == "custom" && strings.Contains(","+s.ContextOverrides+",", ","+key+",")
	}
	// Keep room for tool-loop bursts and a reply. Larger windows need
	// proportionally less padding; don't reserve tens of thousands of tokens.
	if !pinned("compact_reserve_tokens") {
		s.CompactReserveTokens = min(window/8, 8192)
	}
	if !pinned("compact_threshold") {
		s.CompactThreshold = 0.85
		if window < 32768 {
			s.CompactThreshold = 0.80
		}
	}
	if !pinned("compact_keep_recent_messages") {
		s.CompactKeepRecentMessages = min(12, max(2, window/8192))
	}
	if !pinned("max_tool_result_bytes") {
		// In bytes, not tokens. A typical result consumes about 1/8 of
		// the window; preflight still measures the whole request in tokens.
		s.MaxToolResultBytes = min(128*1024, max(1, window/2))
	}
	if !pinned("smart_compact") {
		s.SmartCompact = s.CompactThreshold > 0
	}
	return s
}

func summaryAllowance(window int) int {
	// Include the framing of the flattened summary itself. Even on small
	// windows the instruction and truncation marker have a fixed cost.
	return min(summaryOutputAllowance, max(256, window/2))
}

func contextHint(s Settings, source string, reported int) string {
	switch {
	case s.CompactReserveTokens >= s.ContextLimit:
		return "The response reserve leaves no room for a prompt. Reduce it or use Auto."
	case source == "manual" && reported > 0 && s.ContextLimit > reported:
		return fmt.Sprintf("The configured window exceeds the reported %d tokens. The configured limit takes precedence.", reported)
	case s.CompactThreshold > 0 && int(float64(s.ContextLimit)*s.CompactThreshold) <= s.CompactReserveTokens:
		return "The reserve consumes the compaction budget. Reduce it or raise the threshold."
	case source == "fallback":
		return "Window unknown. Using a provisional budget until the provider reports a limit. If you know the serving window, set it in Context settings under Custom or Manual."
	case source == "registry":
		return "Model specification only. The running server may allocate a smaller window."
	case s.MaxToolResultBytes == 0 || s.MaxToolResultBytes/4 >= s.ContextLimit-s.CompactReserveTokens:
		return "One tool result could fill the window. Consider a smaller byte limit."
	}
	return ""
}
