package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"gogen/internal/config"
)

// The settings panel: layout, keyboard, mouse and the inline editor. The
// data table and the live-apply switch live in settings.go.
//
// Every control has a keyboard equivalent (the project convention: the sidebar
// footer buttons are documented as "same action as the n key"). The mouse is a
// second way to do the same things, never the only way.

const (
	// settingsLabelCol is the label column width in cells (the value column
	// starts after "> " + label + one space).
	settingsLabelCol = 22
	// settingsValueX is the content-relative column where a row's value
	// starts: cursor prefix (2) + label column + gap (1).
	settingsValueX = 2 + settingsLabelCol + 1
	// settingsInnerWidth is the pinned inner width (content + padding). A
	// fixed width keeps the box from resizing as the cursor moves between
	// short and long values; renderBorderedModalWidth clamps it to the
	// terminal.
	settingsInnerWidth = 74
)

// settingsEdit is the inline text editor opened by enter/e on a text, number
// or secret row. It edits a COPY: the row is only updated on commit, so esc
// restores the previous value.
type settingsEdit struct {
	rowIdx int
	buf    []rune
	cursor int
}

// settingsSpan is one clickable value chip, in content-relative columns
// (the same coordinate space the models modal's thinkingChipSpan uses).
type settingsSpan struct {
	x0, x1 int
	value  string
	pin    bool
}

// settingsDisplayRow is one rendered line of the panel: either a group header
// (rowIdx < 0) or a table row.
type settingsDisplayRow struct {
	rowIdx int
	text   string
}

// settingsDisplayRows flattens the table into display rows, inserting a header
// before each group in settingsGroupOrder. Rows whose group is unknown are
// appended after the last group (a table typo stays visible instead of
// silently disappearing).
func settingsDisplayRows() []settingsDisplayRow {
	var out []settingsDisplayRow
	seen := make(map[string]bool, len(settingsGroupOrder))
	add := func(group string) {
		out = append(out, settingsDisplayRow{
			rowIdx: -1,
			// Fill exactly to the content width: "── " + group + " " + rule.
			text: ansiDimOn + "── " + group + " " +
				strings.Repeat("─", max(2, settingsInnerWidth-8-len(group))) + ansiReset,
		})
	}
	for _, group := range settingsGroupOrder {
		seen[group] = true
		added := false
		for i := range settingsTable {
			if settingsTable[i].group != group {
				continue
			}
			if !added {
				add(group)
				added = true
			}
			out = append(out, settingsDisplayRow{rowIdx: i, text: ""})
		}
	}
	// Unknown groups (table typo): keep EVERY row visible, after the known
	// ones, with one header per run of the same group. Membership in `seen` is
	// deliberately NOT a per-row filter here: marking a group as seen on its
	// first row would silently drop that group's remaining rows, leaving the
	// keyboard cursor on rows that are never rendered.
	emitted := ""
	for i := range settingsTable {
		g := settingsTable[i].group
		if seen[g] {
			continue // a known group, already rendered above
		}
		if emitted != g {
			add(g)
			emitted = g
		}
		out = append(out, settingsDisplayRow{rowIdx: i, text: ""})
	}
	return out
}

// settingsDisplayIndex returns the display-row index of a table row (-1 when
// the row is not rendered).
func settingsDisplayIndex(rows []settingsDisplayRow, rowIdx int) int {
	for i, r := range rows {
		if r.rowIdx == rowIdx {
			return i
		}
	}
	return -1
}

// settingsVisibleRows is the window height for the row list, reserving the
// border, title, footer and status line. Computing it here (instead of letting
// clampModalRows truncate the box) keeps every rendered row at its
// hit-testable position: clampModalRows replaces the tail with an overflow
// indicator and preserves the LAST row, which would remap clicks on a short
// terminal.
func (m *Model) settingsVisibleRows() int {
	if m == nil || m.height <= 0 {
		return 24 // unclamped (literal-built test models)
	}
	// Budget: border(2) + title(1) + blank(1) + status(1) + footer(1) +
	// both overflow indicators(2) + margins(2) = 10. Reserving one cell less
	// made clampModalRows drop a row — always the status line, i.e. every
	// "Saved" and validation hint — as soon as both indicators were shown.
	reserved := 10
	return max(4, m.height-reserved)
}

// settingsClampScroll keeps the cursor's display row inside the window.
func (m *Model) settingsClampScroll(rows []settingsDisplayRow, visible int) {
	if len(rows) == 0 {
		m.settingsScroll = 0
		return
	}
	// While the wheel owns the window (settingsScrollFree) the cursor must not
	// drag it back: the user is browsing rows the cursor is not on. The next
	// key press clears the flag, so navigation re-anchors the window.
	if !m.settingsScrollFree {
		idx := settingsDisplayIndex(rows, m.settingsCursor)
		if idx < 0 {
			idx = 0
		}
		if idx < m.settingsScroll {
			m.settingsScroll = idx
		}
		if idx >= m.settingsScroll+visible {
			m.settingsScroll = idx - visible + 1
		}
	}
	maxScroll := max(0, len(rows)-visible)
	if m.settingsScroll > maxScroll {
		m.settingsScroll = maxScroll
	}
	if m.settingsScroll < 0 {
		m.settingsScroll = 0
	}
}

// settingsContent builds the panel's rows plus the two maps the mouse handler
// needs. Rendering and hit-testing share this ONE builder, so they cannot
// drift (the models modal's modelsModalContent contract).
//
// rowAt maps a display-row index (relative to the WINDOW start) to a table
// index; spans maps a table index to its clickable value chips.
func (m *Model) settingsContent() ([]styleLine, map[int]int, map[int][]settingsSpan) {
	rows := settingsDisplayRows()
	visible := m.settingsVisibleRows()
	m.settingsClampScroll(rows, visible)

	cfg := m.settingsRuntimeConfig()
	rowAt := make(map[int]int, visible)
	spans := make(map[int][]settingsSpan, len(settingsTable))

	title, warning, hint := "Settings", "", ""
	if i := m.settingsCursor; i >= 0 && i < len(settingsTable) && settingsTable[i].group == "Context" {
		budget := m.settingsBudget()
		if summary := contextBudgetSummary(budget); summary != "" {
			title += " · " + summary
		}
		warning = singleRow(budget.ContextHint)
		hint = contextSettingHint(settingsTable[i], &cfg, budget)
	}
	out := make([]styleLine, 0, visible+4)
	out = append(out, styleLine{text: title, highlight: true})
	out = append(out, styleLine{text: warning})

	end := min(len(rows), m.settingsScroll+visible)
	if m.settingsScroll > 0 {
		out = append(out, styleLine{text: ansiDimOn + fmt.Sprintf("  ↑ %d more", m.settingsScroll) + ansiReset, preStyled: true})
	}
	for i := m.settingsScroll; i < end; i++ {
		dr := rows[i]
		if dr.rowIdx < 0 {
			out = append(out, styleLine{text: dr.text, preStyled: true})
			continue
		}
		line, rowSpans := m.settingsRowLine(dr.rowIdx, cfg)
		out = append(out, styleLine{text: line, preStyled: true})
		rowAt[len(out)-1] = dr.rowIdx
		if len(rowSpans) > 0 {
			spans[dr.rowIdx] = rowSpans
		}
	}
	if end < len(rows) {
		out = append(out, styleLine{text: ansiDimOn + fmt.Sprintf("  ↓ %d more", len(rows)-end) + ansiReset, preStyled: true})
	}

	// Status line (validation hint / save result), then the footer.
	status := m.settingsStatus
	if status == "" {
		status = hint
	}
	out = append(out,
		styleLine{text: ansiDimOn + "  " + status + ansiReset, preStyled: true},
		styleLine{text: ansiDimOn + "  ↑↓ move   ←→ change   e edit   s save   esc close" + ansiReset, preStyled: true},
	)
	return out, rowAt, spans
}

// settingsRowLine renders ONE table row and its clickable value chips.
func (m *Model) settingsRowLine(rowIdx int, cfg config.Config) (string, []settingsSpan) {
	row := settingsTable[rowIdx]
	selected := rowIdx == m.settingsCursor
	hovered := m.settingsHover == rowIdx+1

	prefix := "  "
	style := ansiDimOn
	if selected {
		prefix = "> "
		style = ansiHighlightOn
	} else if hovered {
		style = ansiCyanOn
	}
	label := padCells(row.label, settingsLabelCol)
	var b strings.Builder
	b.WriteString(style)
	b.WriteString(prefix)
	b.WriteString(label)
	b.WriteString(" ")
	b.WriteString(ansiReset)

	// Editing this row: render the live buffer with a cursor cell.
	if m.settingsEdit != nil && m.settingsEdit.rowIdx == rowIdx {
		caret := m.settingsEdit.cursor
		if row.kind == settingsSecret {
			// Mask the typed key — same rule as the browsing render, so a key is
			// never painted on the terminal. Rune count matches the buffer, so
			// the caret index stays valid.
			if len(m.settingsEdit.buf) == 0 {
				b.WriteString(ansiDimOn + "▏(empty keeps stored)" + ansiReset)
				return b.String(), nil
			}
			masked := []rune(strings.Repeat("•", len(m.settingsEdit.buf)))
			b.WriteString(ansiCyanOn)
			b.WriteString(string(masked[:caret]))
			b.WriteString("▏")
			b.WriteString(string(masked[caret:]))
			b.WriteString(ansiReset)
			return b.String(), nil
		}
		buf := string(m.settingsEdit.buf)
		b.WriteString(ansiCyanOn)
		b.WriteString(string([]rune(buf)[:caret]))
		b.WriteString("▏")
		b.WriteString(string([]rune(buf)[caret:]))
		b.WriteString(ansiReset)
		return b.String(), nil
	}

	value := row.get(&cfg)
	x := settingsValueX
	var spans []settingsSpan
	if row.managedBudget() {
		switch contextManagement(cfg.ContextManagement) {
		case "auto":
			b.WriteString(ansiDimOn + m.adaptiveValue(row) + ansiReset)
			return b.String(), nil
		case "custom":
			pinned := row.pinned(&cfg)
			action := "[p unpin]"
			if !pinned {
				live := m.adaptiveValue(row) + "  "
				b.WriteString(live)
				x += cellWidth(live)
				if row.key == "contextLimit" {
					if !m.settingsBudget().LimitResolved {
						b.WriteString("[e set limit]")
						return b.String(), nil
					}
					action = "[p pin detected]"
				} else {
					if value == "" && row.kind == settingsOnOff {
						value = row.allowed[0]
					}
					action = "[p pin " + settingsDisplayValue(row, value) + "]"
				}
			}
			spans = append(spans, settingsSpan{x0: x, x1: x + cellWidth(action), pin: true})
			b.WriteString(ansiCyanOn + action + ansiReset)
			if !pinned {
				return b.String(), spans
			}
			b.WriteString("  ")
			x += cellWidth(action) + 2
		case "manual":
			if row.key == "contextLimit" && cfg.ContextLimit == 0 {
				b.WriteString("0  (" + m.adaptiveValue(row) + ")")
				return b.String(), nil
			}
		}
	}
	if len(row.allowed) == 0 {
		b.WriteString(settingsDisplayValue(row, value))
		return b.String(), spans
	}

	// Enum/on-off row: one chip per allowed value, the active one bracketed.
	// Brackets (not colour) mark the active value so the panel stays readable
	// under NO_COLOR, and the x-spans drive mouse hit-testing.
	for i, a := range row.allowed {
		if i > 0 {
			b.WriteString("  ")
			x += 2
		}
		// An empty overlay value means "use the default", and the default is
		// the FIRST allowed entry — bracket it so the row shows what is in
		// effect (and so a move starts from what the user sees). The
		// empty-allowed spelling (web_search_backend "" = duckduckgo) is
		// matched by EqualFold as well.
		active := strings.EqualFold(value, a) || (value == "" && i == 0)
		text := " " + settingsDisplayValuePlain(row, a) + " "
		if active {
			text = "[" + settingsDisplayValuePlain(row, a) + "]"
			b.WriteString(ansiCyanOn)
		} else {
			b.WriteString(ansiDimOn)
		}
		spans = append(spans, settingsSpan{x0: x, x1: x + cellWidth(text), value: a})
		b.WriteString(text)
		b.WriteString(ansiReset)
		x += cellWidth(text)
	}
	return b.String(), spans
}

// settingsDisplayValuePlain is settingsDisplayValue without the empty/
// secret placeholders: it labels one ALLOWED value of a chip row.
func settingsDisplayValuePlain(row settingsRow, v string) string {
	if v == "" && row.emptyMeans != "" {
		return row.emptyMeans
	}
	if v == "" {
		return "(default)"
	}
	return v
}

// renderSettingsModal renders the panel inside the shared bordered box.
func (m *Model) renderSettingsModal() string {
	rows, _, _ := m.settingsContent()
	return m.renderBorderedModalWidth(rows, settingsInnerWidth)
}

// openSettings opens the panel with the cursor on the first row.
func (m *Model) openSettings() {
	m.modal = ModalSettings
	m.settingsEdit = nil
	m.settingsStatus = ""
	m.settingsHover = 0
	m.settingsScroll = 0
	if m.settingsCursor < 0 || m.settingsCursor >= len(settingsTable) {
		m.settingsCursor = 0
	}
}

// closeSettings closes the panel, persisting any live change first. Persisting
// on close (rather than on every keystroke) keeps one file write per session
// of editing and matches the panel's "s save" affordance.
func (m *Model) closeSettings() tea.Cmd {
	m.settingsEdit = nil
	m.settingsHover = 0
	m.settingsStatus = ""
	m.persistSettings()
	m.modal = ModalNone
	if m.settingsContextChanged {
		m.settingsContextChanged = false
		return m.requestContextStats()
	}
	return nil
}

// persistSettings writes the effective config when the panel changed
// something. The write goes through the workspace, so it shares the web
// handlers' secret policy (a stored key is preserved, an environment-only key
// is never copied to disk). A workspace-less Model (tests/embeds) only keeps
// the in-memory overlay.
// persistSettings writes the effective config and reports whether it did. A
// Model without a workspace (tests, single-session embeds) keeps the values in
// memory only, so the caller must not claim "Saved".
func (m *Model) persistSettings() bool {
	force := m.settingsForceSecrets
	if !m.settingsDirty || m.workspace == nil {
		m.settingsDirty = false
		m.settingsForceSecrets = false
		return false
	}
	m.workspace.PersistConfig(m.workspace.EffectiveConfig(), force)
	m.settingsDirty = false
	m.settingsForceSecrets = false
	return true
}

// commitSetting validates raw, writes it to the overlay, applies it live and
// marks the panel dirty. Returns false (with a status hint) when the value is
// not acceptable — the caller keeps editing.
func (m *Model) commitSetting(rowIdx int, raw string) bool {
	if rowIdx < 0 || rowIdx >= len(settingsTable) {
		return false
	}
	row := settingsTable[rowIdx]
	if row.kind == settingsSecret && strings.TrimSpace(raw) == "" {
		// Blank keeps the stored key: secrets open with an empty editor (never
		// showing the stored value), so "enter" alone must not clear it.
		// Clearing is a deliberate act in the web modal or the config file.
		m.settingsStatus = row.label + ": unchanged"
		return true
	}
	value, ok := settingsParse(row, raw)
	if !ok {
		m.settingsStatus = fmt.Sprintf("%s: %q is not valid (want %s)", row.label, raw, settingsExpectation(row))
		return false
	}
	cfg := m.settingsRuntimeConfig()
	if row.managedBudget() && contextManagement(cfg.ContextManagement) == "auto" {
		m.settingsStatus = "Choose Custom or Manual to edit this budget."
		return false
	}
	row.set(&cfg, value)
	if row.override != "" && contextManagement(cfg.ContextManagement) == "custom" {
		row.setPin(&cfg, true)
	}
	m.storeSettingsRuntimeConfig(cfg)
	applySetting(newSettingsHost(m), row.key, &cfg)
	m.settingsDirty = true
	if row.group == "Context" {
		m.settingsContextChanged = true
	}
	if row.forceSecrets {
		// The user typed a secret: the persist that follows must write it (the
		// file did not store one before, so the unforced policy would drop it).
		m.settingsForceSecrets = true
	}
	m.settingsStatus = ""
	return true
}

// settingsExpectation renders a row's accepted input for the validation hint.
func settingsExpectation(row settingsRow) string {
	switch row.kind {
	case settingsOnOff:
		return "on or off"
	case settingsEnum:
		if len(row.allowed) == 0 {
			return "a listed value"
		}
		parts := make([]string, len(row.allowed))
		for i, a := range row.allowed {
			if a == "" && row.emptyMeans != "" {
				parts[i] = row.emptyMeans
			} else if a == "" {
				parts[i] = "empty"
			} else {
				parts[i] = a
			}
		}
		return strings.Join(parts, ", ")
	case settingsInt, settingsFloat:
		return fmt.Sprintf("%g..%g", row.min, row.max)
	default:
		return "text"
	}
}

// cycleSetting moves an enum/on-off row (or a number row's step) and commits.
func (m *Model) cycleSetting(rowIdx, direction int) {
	if rowIdx < 0 || rowIdx >= len(settingsTable) {
		return
	}
	row := settingsTable[rowIdx]
	cfg := m.settingsRuntimeConfig()
	current := row.get(&cfg)
	var next string
	switch row.kind {
	case settingsOnOff, settingsEnum:
		next = settingsCycle(row, current, direction)
	case settingsInt, settingsFloat:
		next = settingsStep(row, current, direction)
	default:
		// Text-like rows have no cyclable value: enter opens the editor.
		if direction > 0 {
			m.beginSettingsEdit(rowIdx)
		}
		return
	}
	m.commitSetting(rowIdx, next)
}

// beginSettingsEdit opens the inline editor on a row, seeded with the current
// value (the caret lands at the end).
func (m *Model) beginSettingsEdit(rowIdx int) {
	if rowIdx < 0 || rowIdx >= len(settingsTable) {
		return
	}
	row := settingsTable[rowIdx]
	cfg := m.settingsRuntimeConfig()
	if row.managedBudget() && contextManagement(cfg.ContextManagement) == "auto" {
		m.settingsStatus = "Choose Custom or Manual to edit this budget."
		return
	}
	seed := []rune(row.get(&cfg))
	if row.kind == settingsSecret {
		// Never put a stored key on screen, and never round-trip it through the
		// editor: secrets open EMPTY, and an empty commit means "unchanged".
		seed = nil
	}
	m.settingsEdit = &settingsEdit{rowIdx: rowIdx, buf: seed, cursor: len(seed)}
	m.settingsStatus = ""
}

// commitSettingsEdit validates and applies the editor's buffer, then closes
// the editor. Invalid input keeps the editor open with a hint.
func (m *Model) commitSettingsEdit() {
	if m.settingsEdit == nil {
		return
	}
	edit := m.settingsEdit
	if m.commitSetting(edit.rowIdx, string(edit.buf)) {
		m.settingsEdit = nil
	}
}

// handleSettingsKey dispatches keys while the panel is open.
func (m *Model) handleSettingsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.settingsStatus = ""
	// Any key re-anchors a wheel-scrolled window on the cursor (see
	// settingsClampScroll): the action about to run must be visibly selected.
	m.settingsScrollFree = false
	if m.settingsEdit != nil {
		return m.handleSettingsEditKey(msg)
	}
	rows := settingsDisplayRows()
	switch msg.String() {
	case "esc", "q":
		return m, m.closeSettings()
	case "up", "k":
		if m.settingsCursor > 0 {
			m.settingsCursor--
		}
	case "down", "j":
		if m.settingsCursor < len(settingsTable)-1 {
			m.settingsCursor++
		}
	case "pgup":
		m.settingsCursor = max(0, m.settingsCursor-m.settingsVisibleRows())
	case "pgdown":
		m.settingsCursor = min(len(settingsTable)-1, m.settingsCursor+m.settingsVisibleRows())
	case "home", "g":
		m.settingsCursor = 0
	case "end", "G":
		m.settingsCursor = len(settingsTable) - 1
	case "left", "h":
		m.cycleSetting(m.settingsCursor, -1)
	case "right", "l":
		m.cycleSetting(m.settingsCursor, +1)
	case "enter":
		row := settingsTable[m.settingsCursor]
		if len(row.allowed) > 0 {
			m.cycleSetting(m.settingsCursor, +1)
		} else {
			m.beginSettingsEdit(m.settingsCursor)
		}
	case "e":
		m.beginSettingsEdit(m.settingsCursor)
	case "p":
		m.toggleContextPin(m.settingsCursor)
	case "s":
		m.settingsDirty = true // an explicit save always writes
		if m.persistSettings() {
			m.settingsStatus = "Saved"
		} else {
			// No workspace: the values are live in this process but there is no
			// config file to write. Never claim a save that did not happen.
			m.settingsStatus = "Applied (in-memory only: no config file)"
		}
	}
	// Keep the cursor's display row inside the window for the next render.
	m.settingsClampScroll(rows, m.settingsVisibleRows())
	return m, nil
}

// handleSettingsEditKey edits the open row. Enter commits, esc cancels (the
// row keeps its previous value), ctrl+u clears.
func (m *Model) handleSettingsEditKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	edit := m.settingsEdit
	switch msg.String() {
	case "esc":
		m.settingsEdit = nil
		m.settingsStatus = ""
		return m, nil
	case "enter":
		m.commitSettingsEdit()
		return m, nil
	case "ctrl+u":
		edit.buf = nil
		edit.cursor = 0
		return m, nil
	case "backspace":
		if edit.cursor > 0 {
			edit.buf = append(edit.buf[:edit.cursor-1], edit.buf[edit.cursor:]...)
			edit.cursor--
		}
		return m, nil
	case "delete":
		if edit.cursor < len(edit.buf) {
			edit.buf = append(edit.buf[:edit.cursor], edit.buf[edit.cursor+1:]...)
		}
		return m, nil
	case "left":
		if edit.cursor > 0 {
			edit.cursor--
		}
		return m, nil
	case "right":
		if edit.cursor < len(edit.buf) {
			edit.cursor++
		}
		return m, nil
	case "home":
		edit.cursor = 0
		return m, nil
	case "end":
		edit.cursor = len(edit.buf)
		return m, nil
	}
	// Printable input. Key.Text is populated for printable characters only
	// (special keys and ctrl/alt chords leave it empty), so it is the primary
	// source. A terminal that delivers only the rune code still edits: accept
	// a printable code as a fallback — the control keys (enter CR, tab HT,
	// esc ESC, backspace DEL) and the negative arrow codes are all outside the
	// accepted range and were handled above.
	text := msg.Text
	if text == "" && msg.Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
		if r := msg.Code; r >= 0x20 && r != 0x7f {
			text = string(r)
		}
	}
	if text != "" && !strings.HasPrefix(text, "\x1b") {
		runes := []rune(text)
		buf := make([]rune, 0, len(edit.buf)+len(runes))
		buf = append(buf, edit.buf[:edit.cursor]...)
		buf = append(buf, runes...)
		buf = append(buf, edit.buf[edit.cursor:]...)
		edit.buf = buf
		edit.cursor += len(runes)
	}
	return m, nil
}

// handleSettingsMouse handles pointer events over the panel: press selects a
// row, a press on a value chip applies that value, a press on a text row's
// value opens the editor, the wheel scrolls, and button-less motion highlights
// the row under the pointer. Returns true when consumed.
//
// Contract with handleMouseMsg: releases and drag-motion are NEVER consumed.
// The modal gate forwards releases so an in-flight drag still finalizes, and a
// drag that started before the panel opened must keep receiving motion (the
// same rule handleTocMouse follows).
func (m *Model) handleSettingsMouse(ev mouseEvent) bool {
	if m.modal != ModalSettings || m.width <= 0 || m.height <= 0 {
		return false
	}
	if ev.kind == mouseRelease {
		return false
	}
	if ev.kind == mouseMotion && m.selection != nil && m.selection.Dragging {
		return false
	}
	// Recover the overlay's centered origin exactly like the models modal: the
	// overlay centers the box in the terminal (renderModalOverlay), so measure
	// the rendered box rather than recomputing the layout.
	modal := m.renderSettingsModal()
	boxW := blockWidth(modal)
	boxH := lipgloss.Height(modal)
	ox := (m.width - boxW) / 2
	oy := (m.height - boxH) / 2
	if ev.x < ox || ev.x >= ox+boxW || ev.y < oy || ev.y >= oy+boxH {
		if ev.kind == mouseMotion {
			m.settingsHover = 0
		}
		return false
	}
	relX := ev.x - ox - 3 // border(1) + content padding(2)
	relY := ev.y - oy - 1 // top border

	_, rowAt, spans := m.settingsContent()

	switch ev.kind {
	case mouseWheelEvent:
		// Scroll the row window; never let the wheel reach the covered chat.
		// The window is marked free so the cursor clamp does not undo the
		// scroll on the next render (a key press re-anchors it).
		m.settingsScrollFree = true
		visible := m.settingsVisibleRows()
		rows := settingsDisplayRows()
		if ev.button == tea.MouseWheelUp {
			m.settingsScroll--
		} else {
			m.settingsScroll++
		}
		maxScroll := max(0, len(rows)-visible)
		m.settingsScroll = clamp(m.settingsScroll, 0, maxScroll)
		return true
	case mouseMotion:
		if idx, ok := rowAt[relY]; ok {
			m.settingsHover = idx + 1
		} else {
			m.settingsHover = 0
		}
		return true
	case mousePress:
		if ev.button != tea.MouseLeft {
			return true
		}
		idx, ok := rowAt[relY]
		if !ok {
			return true
		}
		// A click commits any open editor first (commit-on-blur, so clicking
		// away never silently discards typed input). A REJECTED commit keeps
		// the editor open and swallows the click: moving the cursor away from
		// a still-open editor would render the buffer on a row it no longer
		// belongs to.
		if m.settingsEdit != nil {
			m.commitSettingsEdit()
			if m.settingsEdit != nil {
				return true
			}
		}
		m.settingsCursor = idx
		row := settingsTable[idx]
		for _, s := range spans[idx] {
			if relX >= s.x0 && relX < s.x1 {
				if s.pin {
					m.toggleContextPin(idx)
				} else {
					m.commitSetting(idx, s.value)
				}
				return true
			}
		}
		// Value area of a text-like row: open the editor (caret at the end).
		if len(row.allowed) == 0 && relX >= settingsValueX {
			m.beginSettingsEdit(idx)
		}
		return true
	}
	return true
}
