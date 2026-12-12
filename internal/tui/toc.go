package tui

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// tocAnchor is one user prompt in the transcript: the first WRAPPED line
// where it starts (an index into the viewport's line slice) and the raw
// prompt text for the hover preview. The slice is rebuilt on full
// transcript rebuilds (setViewportContent) and extended incrementally by
// the append funnels — the web's appendTocDot/rebuildToc lifecycle.
type tocAnchor struct {
	line int
	text string
}

const (
	// tocPreviewMaxChars caps the hover preview (web TOC_PREVIEW_MAX_CHARS).
	tocPreviewMaxChars = 300
	// tocMinChatWidth: below this the rail and preview would cover too
	// much of a narrow chat column, so the rail stays hidden.
	tocMinChatWidth = 40
)

// isUserPromptLine reports whether a (styled) chat line is a user prompt —
// the "You:" label line. Notice lines ("Notice:") are user-role injected
// but not prompts (web parity: dots mark real user bubbles only).
func isUserPromptLine(line string) bool {
	return strings.HasPrefix(ansi.Strip(line), userLabel+" ")
}

// promptTextOf returns the raw prompt text of a "You:" chat line.
func promptTextOf(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(ansi.Strip(line), userLabel+" "))
}

// tocAppendAnchor records a prompt line just appended at the tail. The
// append funnels move the old last line's wrap into prefixLines BEFORE
// appending, so prefixLines holds the wrapped lines of everything before
// the new last line — its length is the new line's physical start.
func (m *Model) tocAppendAnchor(line string) {
	m.tocAnchors = append(m.tocAnchors, tocAnchor{line: len(m.prefixLines), text: promptTextOf(line)})
}

// tocRefreshLastPrompt keeps the last anchor's text in sync when the last
// chat line (a prompt) is mutated in place (appendToLastLine /
// replaceLastLine). A no-op in the common case — prompt lines are not
// rewritten after being appended.
func (m *Model) tocRefreshLastPrompt() {
	if len(m.chatLines) == 0 || len(m.tocAnchors) == 0 {
		return
	}
	last := m.chatLines[len(m.chatLines)-1]
	a := &m.tocAnchors[len(m.tocAnchors)-1]
	if isUserPromptLine(last) && a.line == len(m.prefixLines) {
		a.text = promptTextOf(last)
	}
}

// tocActiveAnchor is the index of the prompt currently in view (the web's
// updateTocActive rule): the last prompt at or above the 35%-from-top
// line; the last prompt while at the bottom. -1 when there are no prompts.
func (m *Model) tocActiveAnchor() int {
	n := len(m.tocAnchors)
	if n == 0 {
		return -1
	}
	if m.viewport.AtBottom() {
		return n - 1
	}
	probe := m.viewport.YOffset + m.viewport.Height*35/100
	active := 0
	for i, a := range m.tocAnchors {
		if a.line > probe {
			break
		}
		active = i
	}
	return active
}

// tocAnchorAt maps a viewport row to the anchor whose prompt starts there
// (-1 when the row carries no dot).
func (m *Model) tocAnchorAt(y int) int {
	line := m.viewport.YOffset + y
	for i, a := range m.tocAnchors {
		if a.line == line {
			return i
		}
	}
	return -1
}

// tocJumpNext scrolls to the next user prompt below the current view top
// (next=true) or the last prompt above it (next=false) — the keyboard
// access to the rail (the web is mouse-only). False when there is no such
// prompt, so the caller can fall through to normal key handling.
func (m *Model) tocJumpNext(next bool) bool {
	if len(m.tocAnchors) == 0 {
		return false
	}
	if next {
		for _, a := range m.tocAnchors {
			if a.line > m.viewport.YOffset+1 {
				m.viewport.SetYOffset(a.line)
				m.viewportScrolledByUser()
				return true
			}
		}
		return false
	}
	target := -1
	for _, a := range m.tocAnchors {
		if a.line < m.viewport.YOffset {
			target = a.line
		} else {
			break
		}
	}
	if target < 0 {
		return false
	}
	m.viewport.SetYOffset(target)
	m.viewportScrolledByUser()
	return true
}

// handleTocMouse processes pointer events for the prompt rail and returns
// true when the event was consumed (it must not start a text selection).
// Wheel events always fall through to the viewport (web parity: the rail's
// wheel chains to the chat below).
//
// The wide trigger strip is a HOVER surface only. A press belongs to the rail
// just on the dot itself (plus one cell of tolerance) — the rest of the strip
// is ordinary transcript text, and swallowing presses there cost the chat its
// rightmost four columns as a selection surface on every row.
func (m *Model) handleTocMouse(ev mouseEvent) bool {
	if ev.kind == mouseWheelEvent || m.modal != ModalNone {
		return false
	}
	chatW := m.mainWidth()
	enabled := len(m.tocAnchors) > 0 && chatW >= tocMinChatWidth
	railCol := m.sidebarOffsetX() + chatW - 1
	// Trigger strip: the chat's rightmost four cells — the terminal
	// equivalent of the web's ~30px hover zone around the dot column.
	inZone := enabled && ev.x >= railCol-3 && ev.x <= railCol &&
		ev.y >= 0 && ev.y < m.viewport.Height
	switch ev.kind {
	case mouseMotion:
		if m.selection != nil && m.selection.Dragging {
			// An in-flight drag owns the pointer: consuming the motion here
			// froze the selection at the last cell before the strip, so
			// dragging to the right edge — the natural way to select a whole
			// line — silently left the tail out of the copy. Drop the hover
			// too: its dots are pasted over the very cells being selected.
			m.tocHover = false
			m.tocPreview = -1
			return false
		}
		if inZone {
			m.tocHover = true
			m.tocPreview = m.tocAnchorAt(ev.y)
			return true // hovering the strip never drives selection
		}
		if m.tocHover || m.tocPreview >= 0 {
			m.tocHover = false
			m.tocPreview = -1
		}
		return false
	case mousePress:
		if !enabled || ev.button != tea.MouseLeft || ev.y < 0 || ev.y >= m.viewport.Height {
			return false
		}
		// The dot is one cell wide, in the right padding column; one cell of
		// tolerance to its left keeps it clickable without turning the whole
		// hover strip into a dead zone for text selection.
		if ev.x < railCol-1 || ev.x > railCol {
			return false
		}
		if i := m.tocAnchorAt(ev.y); i >= 0 {
			// Web parity: the prompt jumps to the top of the viewport.
			m.viewport.SetYOffset(m.tocAnchors[i].line)
			m.viewportScrolledByUser()
			m.tocPreview = -1
			return true
		}
		// No dot on this row: an ordinary press that starts a selection.
		return false
	}
	return false
}

// applyTocOverlay pastes the prompt rail — and the hover preview when a
// dot is under the pointer — into the rendered frame. Dots occupy the
// viewport's right padding column (the chat column's last cell), so
// transcript text is never covered by a dot. The frame is returned
// unchanged when the rail is not shown (pointer elsewhere, no prompts,
// narrow column, or a modal up).
func (m *Model) applyTocOverlay(frame string) string {
	if !m.tocHover || m.modal != ModalNone || len(m.tocAnchors) == 0 {
		return frame
	}
	chatW := m.mainWidth()
	if chatW < tocMinChatWidth {
		return frame
	}
	lines := strings.Split(frame, "\n")
	railCol := m.sidebarOffsetX() + chatW - 1
	active := m.tocActiveAnchor()
	for i, a := range m.tocAnchors {
		sy := a.line - m.viewport.YOffset
		if sy < 0 || sy >= m.viewport.Height || sy >= len(lines) {
			continue
		}
		glyph, style := "·", ansiDimOn
		if i == active {
			glyph, style = "●", ansiCyanOn
		}
		pasteCell(&lines, sy, railCol, style+glyph+ansiReset)
	}
	if m.tocPreview >= 0 && m.tocPreview < len(m.tocAnchors) {
		if sy := m.tocAnchors[m.tocPreview].line - m.viewport.YOffset; sy >= 0 && sy < m.viewport.Height {
			m.pasteTocTooltip(lines, railCol, sy)
		}
	}
	return strings.Join(lines, "\n")
}

// pasteTocTooltip renders the hover preview (the web's showTocTooltip): a
// small bordered box with "Prompt N" and the raw text, opened to the LEFT
// of the rail and clamped inside the chat column and the viewport rows.
func (m *Model) pasteTocTooltip(lines []string, railCol, dotY int) {
	a := m.tocAnchors[m.tocPreview]
	text := a.text
	if r := []rune(text); len(r) > tocPreviewMaxChars {
		text = string(r[:tocPreviewMaxChars]) + "…"
	}
	chatW := m.mainWidth()
	w := min(40, chatW-6)
	if w < 12 {
		return
	}
	box := buildTocTooltipBox(text, m.tocPreview, w)
	if m.viewport.Height < len(box) {
		// The box is taller than the viewport: clamping y to 0 would paste
		// its lower rows over the divider, composer, and status bar (the
		// pointer can still hover the rail on a one-row viewport). Skip.
		return
	}

	x := railCol - w - 1
	if x < m.sidebarOffsetX() {
		x = m.sidebarOffsetX()
	}
	y := dotY - len(box)/2
	if y < 0 {
		y = 0
	}
	if maxY := m.viewport.Height - len(box); y > maxY {
		y = max(0, maxY)
	}
	for i, row := range box {
		pasteCell(&lines, y+i, x, row)
	}
}

// normalizeTooltipText makes a prompt safe to paint inside the tooltip box:
// tabs are expanded to the transcript's tabWidthCells (the terminal would
// otherwise jump to its own tab stop) and every other row-breaking rune (CR,
// DEL/C1, the remaining C0 controls) becomes a space, while the prompt's own
// line breaks are preserved — each becomes a box row.
func normalizeTooltipText(text string) string {
	if !hasRowBreakingRune(text) {
		return text
	}
	lines := strings.Split(text, "\n")
	spaces := strings.Repeat(" ", tabWidthCells)
	for i, l := range lines {
		lines[i] = singleRow(strings.ReplaceAll(l, "\t", spaces))
	}
	return strings.Join(lines, "\n")
}

// buildTocTooltipBox renders the hover preview's bordered box ("Prompt N"
// plus up to six wrapped lines of the prompt text) at the given visible
// width; every row is exactly w cells wide. Extracted from pasteTocTooltip
// so the geometry is unit-testable.
func buildTocTooltipBox(text string, index, w int) []string {
	// The prompt text is RAW input (pasted code, command output): a TAB is
	// expanded by the terminal to the next tab stop while the box measured it
	// as a single cell (and ansi.Wrap counts it as one, so the row wraps
	// early), and a CR sends the pen back over the row — either way the box
	// row paints wider than its border, the terminal soft-wraps it and every
	// row below shifts. Expand tabs (the transcript's rule, see wrapLine) and
	// neutralize the other row-breaking runes, keeping the prompt's own line
	// breaks (they become box rows below).
	text = normalizeTooltipText(text)
	// wrapCells, not lipgloss.Wrap: a prompt holding a ZWJ/skin-tone cluster
	// would wrap late by the grapheme-vs-wcwidth difference and the box row
	// would come out wider than its border (see cellWidth).
	body := strings.Split(wrapCells(text, w-4), "\n")
	if len(body) > 6 {
		body = body[:6]
		// The ellipsis must fit the row's padding budget: cut the line to
		// w-5 cells BEFORE appending, so the clamped row stays within the
		// box (appending "…" to a full w-4 line rendered that row one cell
		// wider than the border).
		body[5] = cutCells(body[5], 0, w-5) + "…"
	}
	box := make([]string, 0, len(body)+3)
	// Every border glyph carries its own dim style: the box is pasted into
	// frame rows whose SGR state may be open mid-row, and an unstyled
	// border would inherit the transcript text's color at the paste point.
	box = append(box, ansiDimOn+"╭"+strings.Repeat("─", w-2)+"╮"+ansiReset)
	label := ansiHighlightOn + "Prompt " + strconv.Itoa(index+1) + ansiReset
	box = append(box, ansiDimOn+"│"+ansiReset+"  "+label+strings.Repeat(" ", max(0, w-4-cellWidth(label)))+ansiDimOn+"│"+ansiReset)
	for _, b := range body {
		box = append(box, ansiDimOn+"│"+ansiReset+"  "+ansiDimOn+b+strings.Repeat(" ", max(0, w-4-cellWidth(b)))+"│"+ansiReset)
	}
	box = append(box, ansiDimOn+"╰"+strings.Repeat("─", w-2)+"╯"+ansiReset)
	return box
}

// pasteCell replaces the frame row's cells starting at column x with
// segment (ANSI-aware: surrounding cells survive). The cut points can land
// mid-styled text, so whatever SGR state is open at the left cut is
// terminated before the segment — an unstyled pasted border would
// otherwise inherit the row's open style (the tooltip's box border
// rendered in the transcript text's color) — and the state active at the
// right cut is re-opened so the remaining cells keep their style.
// Out-of-range rows are ignored; a segment running past the row's end is
// clipped.
func pasteCell(lines *[]string, y, x int, segment string) {
	if y < 0 || y >= len(*lines) {
		return
	}
	row := (*lines)[y]
	w := cellWidth(row)
	if x >= w {
		return
	}
	sw := cellWidth(segment)
	if x+sw > w {
		segment = cutCells(segment, 0, w-x)
		sw = cellWidth(segment)
	}
	var b strings.Builder
	b.WriteString(cutCells(row, 0, x))
	if openSGRAt(row, x) != "" {
		b.WriteString(ansi.ResetStyle)
	}
	b.WriteString(segment)
	if open := openSGRAt(row, x+sw); open != "" {
		b.WriteString(open)
	}
	b.WriteString(cutCells(row, x+sw, w))
	(*lines)[y] = b.String()
}

// openSGRAt returns the SGR styling that is active at the given printable
// cell offset within row: the SGR sequences applied since the last full
// reset ("" when the style is default). The walk uses the Wc-width decoder
// so the cell counter agrees with cellWidth and cutCells — otherwise a wide
// grapheme would advance this counter by a different amount than the cut that
// asked for it, and the style would be isolated at the wrong cell.
func openSGRAt(row string, cell int) string {
	var open []string
	var state byte
	cells := 0
	for i := 0; i < len(row); {
		seq, width, n, newState := ansi.DecodeSequenceWc(row[i:], state, nil)
		if width > 0 && cells >= cell {
			// The next cell belongs to the right side of the cut.
			break
		}
		if width == 0 {
			if sgrParams, ok := sgrSequenceParams(seq); ok {
				if sgrParams == "" || sgrParams == "0" {
					open = open[:0] // full reset
				} else {
					open = append(open, seq)
				}
			}
		} else {
			cells += width
		}
		state = newState
		if n <= 0 {
			break // defensive: DecodeSequence always consumes ≥ 1 byte
		}
		i += n
	}
	return strings.Join(open, "")
}

// sgrSequenceParams reports whether seq is an SGR (Select Graphic
// Rendition, "\x1b[...m") sequence and returns its parameter part.
func sgrSequenceParams(seq string) (string, bool) {
	if len(seq) < 3 || seq[0] != '\x1b' || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return "", false
	}
	return seq[2 : len(seq)-1], true
}
