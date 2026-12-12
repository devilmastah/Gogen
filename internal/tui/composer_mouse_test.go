package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// The composer is a text field, so the pointer must reach it: a click on the
// input band focuses it and places the caret, a drag selects the draft, and the
// copy chord copies that selection. Before this there was NO mouse path into
// the composer at all — every press below the transcript was dropped (the
// transcript's selection handler declines rows past the viewport, and nothing
// else looked at them), so with the transcript focused the input field could
// only be re-entered from the keyboard.

// composerTestModel builds a model whose input band is easy to address: no
// sidebar (so terminal columns are chat columns) and a real SetSize layout.
func composerTestModel(t *testing.T, w, h int) *Model {
	t.Helper()
	m := dragModel(t)
	m.sidebarVisible = false
	// Match NewModel's composer: no prompt and no line-number gutter, so the
	// textarea's own coordinate space starts at the band's left edge (see
	// composer_mouse.go's coordinate contract).
	m.textarea.Prompt = ""
	m.textarea.ShowLineNumbers = false
	// The bare test constructor installs no keymap; the copy chord needs it.
	m.keys = DefaultKeyMap
	m.SetSize(w, h)
	m.chatLines = []string{"You: hi", "GoGen: hello"}
	m.setViewportContent()
	return m
}

// composerRow0 is the first absolute frame row of the composer.
func composerRow0(t *testing.T, m *Model) int {
	t.Helper()
	_, top, rows, ok := m.composerBandGeometry()
	if !ok {
		t.Fatal("composer band geometry not addressable")
	}
	if rows < 1 {
		t.Fatalf("composer has %d rows", rows)
	}
	return top
}

// keyPressCtrlShiftC is the copy chord's key message (the shape the tests in
// selection_test.go pin).
func keyPressCtrlShiftC() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl | tea.ModShift}
}

func TestComposerClickFocusesInput(t *testing.T) {
	for _, focus := range []FocusTarget{FocusViewport, FocusSidebar, FocusInput} {
		t.Run(focusName(focus), func(t *testing.T) {
			m := composerTestModel(t, 80, 24)
			m.focus = focus
			m.textarea.Blur()
			m.textarea.SetValue("draft")

			row := composerRow0(t, m)
			mod, cmd := m.Update(tea.MouseClickMsg{X: 4, Y: row, Button: tea.MouseLeft})
			m = mod.(*Model)
			if m.focus != FocusInput {
				t.Fatalf("focus = %v after clicking the composer, want FocusInput", m.focus)
			}
			if !m.textarea.Focused() {
				t.Fatal("textarea not focused after clicking the composer")
			}
			if cmd == nil {
				t.Fatal("no command returned: the caret blink must restart")
			}
		})
	}
}

func focusName(f FocusTarget) string {
	switch f {
	case FocusInput:
		return "input focus"
	case FocusViewport:
		return "viewport focus"
	case FocusSidebar:
		return "sidebar focus"
	}
	return "unknown"
}

// TestComposerClickPlacesCaret pins the caret mapping: the click column is the
// caret column (the textarea's own PositionAt contract), and typing continues
// from there.
func TestComposerClickPlacesCaret(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.textarea.SetValue("abcdef")
	row := composerRow0(t, m)

	m.handleMouseMsg(tea.MouseClickMsg{X: 3, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseReleaseMsg{X: 3, Y: row, Button: tea.MouseLeft})

	mod, _ := m.Update(tea.KeyPressMsg{Code: 'X', Text: "X"})
	m = mod.(*Model)
	if got := m.textarea.Value(); got != "abcXdef" {
		t.Fatalf("value = %q after clicking column 3 and typing, want %q", got, "abcXdef")
	}
}

// TestComposerClickOnSecondLine places the caret on the clicked draft line.
func TestComposerClickOnSecondLine(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.textarea.SetValue("first\nsecond")
	row := composerRow0(t, m)

	// Column 3 of the composer's second row = after "sec" on line 2.
	m.handleMouseMsg(tea.MouseClickMsg{X: 3, Y: row + 1, Button: tea.MouseLeft})
	mod, _ := m.Update(tea.KeyPressMsg{Code: 'X', Text: "X"})
	m = mod.(*Model)
	if got := m.textarea.Value(); got != "first\nsecXond" {
		t.Fatalf("value = %q, want %q", got, "first\nsecXond")
	}
}

// TestComposerDragSelectsDraft: press → motion → release selects the draft text
// and the copy chord copies it.
func TestComposerDragSelectsDraft(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.textarea.SetValue("hello world")
	row := composerRow0(t, m)

	m.handleMouseMsg(tea.MouseClickMsg{X: 0, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseMotionMsg{X: 5, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseReleaseMsg{X: 5, Y: row, Button: tea.MouseLeft})

	if got := m.textarea.SelectedText(); got != "hello" {
		t.Fatalf("composer selection = %q, want %q", got, "hello")
	}
	if m.composerDragging {
		t.Fatal("drag still marked in flight after the release")
	}

	var copied string
	orig := writeClipboard
	writeClipboard = func(s string) error { copied = s; return nil }
	t.Cleanup(func() { writeClipboard = orig })

	m.Update(keyPressCtrlShiftC())
	if copied != "hello" {
		t.Fatalf("copy chord copied %q, want the composer's %q", copied, "hello")
	}
	if !strings.Contains(m.statusMsg, "Copied 5 chars") {
		t.Fatalf("status = %q, want the copy confirmation", m.statusMsg)
	}
}

// TestComposerCopyPrefersComposerOverTranscript: both selections can exist at
// once; the chord copies the one in the field the user is typing in.
func TestComposerCopyPrefersComposerOverTranscript(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.chatLines = []string{"transcript text here"}
	m.setViewportContent()
	m.selection = &SelectionState{Active: true, StartX: 0, StartY: 0, EndX: 10, EndY: 0}
	m.textarea.SetValue("draft text")
	row := composerRow0(t, m)
	m.handleMouseMsg(tea.MouseClickMsg{X: 0, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseMotionMsg{X: 5, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseReleaseMsg{X: 5, Y: row, Button: tea.MouseLeft})

	var copied string
	orig := writeClipboard
	writeClipboard = func(s string) error { copied = s; return nil }
	t.Cleanup(func() { writeClipboard = orig })

	m.Update(keyPressCtrlShiftC())
	if copied != "draft" {
		t.Fatalf("copied %q, want the composer selection %q", copied, "draft")
	}
}

// TestComposerClickDropsTranscriptSelection: clicking into the field means the
// user is done with the transcript selection; the stale highlight and its copy
// hint must go.
func TestComposerClickDropsTranscriptSelection(t *testing.T) {
	for _, dragging := range []bool{false, true} {
		t.Run(fmt.Sprintf("dragging=%v", dragging), func(t *testing.T) {
			m := composerTestModel(t, 80, 24)
			m.selection = &SelectionState{Active: true, Dragging: dragging, StartX: 0, StartY: 0, EndX: 3, EndY: 0}
			m.selectionYOff = 0
			m.statusMsg = "Selected 4 chars — ctrl+shift+c to copy"
			row := composerRow0(t, m)

			m.handleMouseMsg(tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
			if m.selection != nil {
				t.Fatal("transcript selection kept after clicking the composer")
			}
			if m.statusMsg != "" {
				t.Fatalf("stale status line kept: %q", m.statusMsg)
			}
			// A drag whose release was lost must not stay latched either: with
			// the selection gone the wheel keeps scrolling.
			if m.selectionYOff != -1 {
				t.Fatalf("frozen scroll offset kept: %d", m.selectionYOff)
			}
		})
	}
}

// TestComposerClickWithSidebarVisible pins the horizontal offset: the chat
// column starts right of the sessions panel, so a click inside the composer
// maps to the draft column after that offset is removed.
func TestComposerClickWithSidebarVisible(t *testing.T) {
	m := dragModel(t) // sidebar visible, width 26
	m.textarea.Prompt = ""
	m.textarea.ShowLineNumbers = false
	m.keys = DefaultKeyMap
	m.SetSize(100, 24)
	m.textarea.SetValue("abcdef")
	offset := m.sidebarOffsetX()
	if offset == 0 {
		t.Skip("panel auto-hidden")
	}
	row := composerRow0(t, m)

	// x = offset + 3 → composer column 3 → caret after "abc".
	m.handleMouseMsg(tea.MouseClickMsg{X: offset + 3, Y: row, Button: tea.MouseLeft})
	m.handleMouseMsg(tea.MouseReleaseMsg{X: offset + 3, Y: row, Button: tea.MouseLeft})
	mod, _ := m.Update(tea.KeyPressMsg{Code: 'X', Text: "X"})
	m = mod.(*Model)
	if got := m.textarea.Value(); got != "abcXdef" {
		t.Fatalf("value = %q, want %q", got, "abcXdef")
	}
}

// TestComposerClickOnStripDoesNotMoveCaret: the progress strip is part of the
// band but holds no draft text — a click there focuses the composer and leaves
// the caret alone.
func TestComposerClickOnStripDoesNotMoveCaret(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.textarea.SetValue("abcdef")
	m.textarea.CursorStart()
	m.streaming = true
	m.spinner = newProgressSpinner()
	m.progressPhase = progressThinking
	m.relayout()

	bandTop, _, _, ok := m.composerBandGeometry()
	if !ok {
		t.Fatal("band not addressable")
	}
	if !strings.Contains(stripANSI(m.renderMainColumn()), "thinking") {
		t.Fatal("test setup: the busy strip is not rendered")
	}
	m.handleMouseMsg(tea.MouseClickMsg{X: 6, Y: bandTop, Button: tea.MouseLeft})
	if got := m.textarea.SelectedText(); got != "" {
		t.Fatalf("clicking the strip selected %q", got)
	}
	mod, _ := m.Update(tea.KeyPressMsg{Code: 'X', Text: "X"})
	m = mod.(*Model)
	if got := m.textarea.Value(); got != "Xabcdef" {
		t.Fatalf("value = %q: the caret moved on a strip click", got)
	}
}

// TestTranscriptClickStillSelects: the composer handler must decline every row
// that belongs to the transcript.
func TestTranscriptClickStillSelects(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.chatLines = []string{"transcript row"}
	m.setViewportContent()
	m.focus = FocusViewport

	m.handleMouseMsg(tea.MouseClickMsg{X: 2, Y: 0, Button: tea.MouseLeft})
	if m.focus != FocusViewport {
		t.Fatalf("focus = %v: a transcript press must not steal focus", m.focus)
	}
	if m.selection == nil || !m.selection.Active {
		t.Fatal("transcript press did not start a selection")
	}
}

// TestComposerClickIgnoredUnderModal: an overlay owns the pointer; the composer
// underneath must stay untouched.
func TestComposerClickIgnoredUnderModal(t *testing.T) {
	m := composerTestModel(t, 80, 24)
	m.textarea.SetValue("abcdef")
	m.focus = FocusViewport
	row := composerRow0(t, m)
	m.modal = ModalHelp

	m.handleMouseMsg(tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if m.focus != FocusViewport {
		t.Fatalf("focus = %v under a modal, want it unchanged", m.focus)
	}
}

// TestComposerGeometryMatchesRender pins the hit-test geometry to the rendered
// band: the computed composer rows must be the rows holding the draft, in both
// the idle and the busy layout.
func TestComposerGeometryMatchesRender(t *testing.T) {
	for _, h := range []int{24, 12, 9, 8} {
		for _, busy := range []bool{false, true} {
			m := composerTestModel(t, 80, h)
			m.textarea.SetValue("draft line")
			if busy {
				m.streaming = true
				m.spinner = newProgressSpinner()
				m.progressPhase = progressThinking
				m.relayout()
			}
			bandTop, top, rows, ok := m.composerBandGeometry()
			if !ok {
				t.Fatalf("h=%d busy=%v: band not addressable", h, busy)
			}
			if rows != m.textarea.Height() {
				t.Fatalf("h=%d busy=%v: geometry rows=%d, textarea height=%d", h, busy, rows, m.textarea.Height())
			}
			if stripRows := m.busyStripRows(); top != bandTop+stripRows {
				t.Fatalf("h=%d busy=%v: composer top %d, want band top %d + %d strip rows", h, busy, top, bandTop, stripRows)
			}
			frameRows := strings.Split(stripANSI(m.renderMainColumn()), "\n")
			if len(frameRows) != h {
				t.Fatalf("h=%d busy=%v: frame has %d rows, want %d", h, busy, len(frameRows), h)
			}
			if !strings.Contains(frameRows[top], "draft line") {
				t.Fatalf("h=%d busy=%v: row %d is not the composer's first row: %q", h, busy, top, frameRows[top])
			}
		}
	}
}

// TestComposerKeepsItsRowsAtTurnBoundaries is the reported "the input bar jumps
// around": the busy strip took a row OUT of the composer, which is anchored at
// the bottom of the band, so the draft (and the caret in it) moved down one row
// at every turn start and back at turn end. The strip now takes its row from
// the transcript instead, so the composer's rows — and the status bar's — are
// identical in both states.
func TestComposerKeepsItsRowsAtTurnBoundaries(t *testing.T) {
	for _, h := range []int{24, 20, 12, 9, 8} {
		t.Run(fmt.Sprintf("%d rows", h), func(t *testing.T) {
			m := composerTestModel(t, 80, h)
			m.textarea.SetValue("line one\nline two\nline three")

			composerRows := func() (first, last int) {
				rows := strings.Split(stripANSI(m.renderMainColumn()), "\n")
				first, last = -1, -1
				for i, r := range rows {
					if strings.Contains(r, "line one") || strings.Contains(r, "line two") || strings.Contains(r, "line three") {
						if first < 0 {
							first = i
						}
						last = i
					}
				}
				return first, last
			}

			idleFirst, idleLast := composerRows()
			if idleFirst < 0 {
				t.Fatal("test setup: draft not found in the idle frame")
			}

			m.streaming = true
			m.spinner = newProgressSpinner()
			m.progressPhase = progressThinking
			m.relayout()
			if !strings.Contains(stripANSI(m.renderMainColumn()), "thinking") {
				t.Fatal("test setup: the busy strip is not rendered")
			}
			busyFirst, busyLast := composerRows()
			if busyFirst != idleFirst || busyLast != idleLast {
				t.Fatalf("turn start moved the composer: idle rows %d..%d, busy rows %d..%d",
					idleFirst, idleLast, busyFirst, busyLast)
			}

			// The compaction strip goes through the same budget.
			m.streaming = false
			m.compacting = true
			m.relayout()
			compactFirst, compactLast := composerRows()
			if compactFirst != idleFirst || compactLast != idleLast {
				t.Fatalf("compaction moved the composer: idle rows %d..%d, compacting rows %d..%d",
					idleFirst, idleLast, compactFirst, compactLast)
			}

			// Turn end restores the idle layout exactly.
			m.compacting = false
			m.relayout()
			afterFirst, afterLast := composerRows()
			if afterFirst != idleFirst || afterLast != idleLast {
				t.Fatalf("turn end moved the composer: idle rows %d..%d, after rows %d..%d",
					idleFirst, idleLast, afterFirst, afterLast)
			}

			// And the frame still fills the terminal exactly in every state.
			for _, busy := range []bool{false, true} {
				m.streaming = busy
				m.relayout()
				if rows := len(strings.Split(m.renderMainColumn(), "\n")); rows != h {
					t.Fatalf("busy=%v: frame has %d rows in a %d-row terminal", busy, rows, h)
				}
			}
		})
	}
}
