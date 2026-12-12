package tui

import (
	tea "charm.land/bubbletea/v2"
)

// Composer mouse support: the input band is a text field, so it must behave
// like one — a click anywhere on it focuses the composer and puts the caret
// where the pointer is, and a drag selects the draft text (the textarea's
// BeginSelection/ExtendSelection/EndSelection API, which also renders the
// highlight). Before this, a click on the composer band was dropped on the
// floor: with the transcript focused (after esc, or after a mouse click that
// started a selection there) there was NO mouse path back into the input — you
// had to find "i" or esc on the keyboard, which is what "sometimes I can't
// select the input field by mouse" was.
//
// The coordinate mapping mirrors the transcript's (selection.go): the pane's
// own offset is removed, and the textarea's API takes composer-relative cells.

// composerBandGeometry returns the frame rows of the input band, in absolute
// terminal rows (the frame's own row indices, which equal terminal rows only
// because the frame is exactly m.height rows — the layout's invariant).
//
//	bandTop      first band row (the progress strip's row while a turn runs)
//	composerTop  first composer row (the strip's row when it is rendered)
//	composerRows the composer's row count (== m.textarea.Height())
//
// The geometry mirrors renderMainColumn bottom-up, the same way SetSize
// budgets it: the status bar owns the frame's last row, the composer sits
// directly above it, and the strip (busyStripRows) above that. ok is false
// before the first SetSize, where there is no frame to hit-test.
func (m *Model) composerBandGeometry() (bandTop, composerTop, composerRows int, ok bool) {
	if m.height <= 0 || m.width <= 0 {
		return 0, 0, 0, false
	}
	composerRows = m.textarea.Height()
	if composerRows < 1 {
		composerRows = 1
	}
	stripRows := m.busyStripRows()
	bandTop = m.height - 1 - composerRows - stripRows
	composerTop = bandTop + stripRows
	if bandTop < m.viewport.Height {
		// Too short for the budgeted layout (a 1-2 row terminal): the band
		// overlaps the transcript, so there is nothing safe to hit-test.
		// (Equality is legitimate — without the divider row the band starts
		// directly below the transcript.)
		return 0, 0, 0, false
	}
	return bandTop, composerTop, composerRows, true
}

// composerCoords maps a terminal-relative mouse position to textarea-relative
// coordinates (0,0 = the composer's top-left cell). inComposer is false when
// the position is outside the composer's own rows — a click on the strip row
// focuses the composer but must not move the caret.
func (m *Model) composerCoords(ev mouseEvent) (x, y int, inComposer bool) {
	_, composerTop, composerRows, ok := m.composerBandGeometry()
	if !ok {
		return 0, 0, false
	}
	x = ev.x - m.sidebarOffsetX()
	y = ev.y - composerTop
	if x < 0 {
		return 0, 0, false // over the sessions panel column
	}
	if y < 0 || y >= composerRows {
		return x, y, false // the strip row, or past the composer's rows
	}
	return x, y, true
}

// handleComposerMouse processes pointer events for the input band: a left
// press focuses the composer (with the caret placed under the pointer), a drag
// extends the composer's text selection, and the release ends it.
//
// It never consumes the wheel (the transcript keeps scrolling under the
// pointer) and, on a press, never acts on rows that belong to the transcript
// (y < viewport.Height) or to the sessions panel (x < sidebarOffsetX) — those
// keep their own handlers. Releases are only consumed while a composer drag is
// in flight, so an in-flight transcript drag still finalizes.
func (m *Model) handleComposerMouse(ev mouseEvent) (bool, tea.Cmd) {
	switch ev.kind {
	case mouseWheelEvent:
		return false, nil
	case mouseMotion:
		if !m.composerDragging || ev.button != tea.MouseLeft {
			return false, nil
		}
		if x, y, inComposer := m.composerCoords(ev); inComposer {
			m.textarea.ExtendSelection(x, y)
		}
		return true, nil
	case mouseRelease:
		if !m.composerDragging {
			return false, nil
		}
		m.composerDragging = false
		m.textarea.EndSelection()
		return true, nil
	}

	// Press.
	if ev.button != tea.MouseLeft {
		return false, nil
	}
	if ev.y < m.viewport.Height || ev.x < m.sidebarOffsetX() {
		return false, nil // the transcript / the sessions panel own the press
	}
	var cmd tea.Cmd
	if m.focus != FocusInput {
		m.focus = FocusInput
		cmd = m.textarea.Focus()
	}
	// A click on the band means the user is done with the transcript: drop any
	// selection highlight (and the "ctrl+shift+c to copy" hint that belongs to
	// it) instead of leaving a stale one behind for the next copy chord.
	if m.selection != nil {
		m.clearSelection()
	}
	m.statusMsg = ""
	// Restart the caret blink: clicks on the chrome arrive while the textarea
	// may have been blurred (viewport/sidebar focus) or left idle.
	if cmd == nil {
		cmd = m.textarea.Focus()
	}
	if m.composerDragging {
		// A drag whose release was lost (focus switch, modal, dropped event):
		// a fresh press is a fresh anchor.
		m.composerDragging = false
		m.textarea.EndSelection()
	}
	if x, y, inComposer := m.composerCoords(ev); inComposer {
		m.textarea.BeginSelection(x, y)
		m.composerDragging = true
	} else {
		// Rows without draft text under them (the strip, or below the last
		// line of a short band): focus only, and drop any stale composer
		// selection so a later copy chord cannot pick up text the user can no
		// longer see highlighted.
		m.textarea.ClearSelection()
	}
	return true, cmd
}

// copyComposerSelection copies the composer's mouse selection, reporting
// whether there was one. The copy chord prefers it over the transcript
// selection: with text highlighted in the input field, that is what the user
// means by "copy".
func (m *Model) copyComposerSelection() (bool, tea.Cmd) {
	text := m.textarea.SelectedText()
	if text == "" {
		return false, nil
	}
	return true, m.writeSelection(text)
}
