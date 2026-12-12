package tui

import (
	"context"
	"fmt"
	"os"
	"strings"

	"gogen/internal/agent"
	"gogen/internal/textutil"

	tea "charm.land/bubbletea/v2"
)

// tabWidthCells mirrors the viewport render style's default TabWidth
// (lipgloss expands every tab to this many spaces before its own wrap
// pass — a plain replace, not tab stops).
const tabWidthCells = 4

// wrapWidth returns the available width for word-wrapping inside the viewport:
// the viewport's CONTENT width, i.e. exactly what View() paints (see
// Viewport.View — the padding is added there, not by lipgloss).
//
// It used to floor at 10 cells, so on a terminal narrower than ~14 columns the
// transcript wrapped at 10 and fitRows then truncated the rows to the real
// content width — silently clipping the right-hand cells of every long line
// (a 12-cell terminal painted 8 of every 10 wrapped cells: two characters lost
// per row). The floor cannot conjure room the viewport does not have; wrapping
// at the content width keeps every wrapped row paintable and leaves the
// horizontal-scroll path (xOffset) for deliberate scrolling only.
func (m *Model) wrapWidth() int {
	w := m.viewport.Width - m.viewport.Style.GetHorizontalFrameSize()
	if w < 1 {
		w = 1
	}
	return w
}

// normalizeCR removes carriage returns from a chat line before it is
// wrapped. A CR is the one raw control byte that survives the whole render
// pipeline as a real cursor move: ultraviolet's printString handles exactly
// three cursor-affecting inputs — "\n" (y++), "\r" (x = the FRAME's left
// margin) and SGR — and drops every other escape. So a CR left in a chat
// line makes the renderer send the pen back to column 0 of the frame and
// repaint over whatever sits there, wiping the sidebar, the divider and the
// left of the transcript row.
//
// Command output is the source: execute_command and bash_persistent return
// child bytes verbatim, and handleStreamToolResult splits the result on "\n"
// only, so every CRLF leaves a trailing CR and a progress bar
// ("10%\r50%\rdone") leaves mid-line ones. That made the frame's painted
// rows disagree with the model's cell model, which is what breaks the layout.
//
// CRLF collapses to LF (the newline it already is — SetContent/SetContentMax
// have always done this); a bare CR is dropped, because in a static
// transcript its only meaning ("overwrite this row") cannot be honoured and
// keeping it is what corrupts the frame. The content of the row is
// unchanged, so no output is lost. This runs on every wrap, so the
// streaming and renderMessages history paths are both covered.
func normalizeCR(line string) string {
	if !strings.ContainsRune(line, '\r') {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c != '\r' {
			b.WriteByte(c)
			continue
		}
		// CRLF: the CR is redundant, the following LF already breaks the
		// line. A bare CR falls through and is dropped.
		if i+1 < len(line) && line[i+1] == '\n' {
			continue
		}
	}
	return b.String()
}

// sanitizeChatControls replaces the runes a frame row must never hold — the
// C0 controls other than ESC (which starts the SGR styling the renderer
// writes) and LF (the transcript's own line break), plus DEL and the C1 range,
// where a terminal may read 0x9B as CSI — with a space. It mirrors singleRow,
// but keeps newlines: a chat line is multi-line content, and wrapLine splits
// it into rows AFTER this pass.
//
// The transcript already normalizes CR (normalizeCR) and TAB (expanded above),
// which are the two row-breakers a command's output actually produces. The
// rest arrive from binary/odd tool output (a NUL from a file dump, a C1 byte
// from a mis-decoded stream): they are zero-width to the frame's measure but
// not necessarily to the terminal, so they are the same class of corruption —
// measured one width, painted another.
func sanitizeChatControls(s string) string {
	clean := true
	for _, r := range s {
		if r != '\n' && isRowBreakingRune(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r != '\n' && isRowBreakingRune(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// wrapLine wraps a single chat line ready for display. lipgloss.Wrap does
// word-wrapping plus hard-wrapping of overlong tokens (URLs, paths, etc.) in
// one pass, and re-applies any SGR style that is still open onto every
// continuation line while closing it before end-of-line — so styles survive
// wrapping without manual SGR bookkeeping here (the hand-rolled tracker this
// replaced was the source of the v2 label-bleed bug fixed in a3b358b).
func (m *Model) wrapLine(line string) []string {
	w := m.wrapWidth()
	// Drop carriage returns BEFORE wrapping (see normalizeCR): a CR is the
	// one byte that makes the renderer move the pen, and wrapping around it
	// would spread the repaint over several rows.
	line = normalizeCR(line)
	// Expand tabs BEFORE wrapping. Widths disagree on a raw tab: the wrap
	// pass counts it as one cell, cellWidth as zero, and the
	// viewport's View render replaces it with tabWidthCells spaces before its
	// own wrap pass. A tab near the wrap boundary therefore passed through
	// here as a single ≤limit part and then re-wrapped inside View onto two
	// terminal rows — every row below it shifted down one, scrolling landed
	// on the wrong row, and the top of the message appeared stuck. Only
	// tab-bearing lines were affected (diffs, tool output, pasted code).
	// Pre-expanding makes the wrap pass see exactly what the render pass sees.
	line = strings.ReplaceAll(line, "\t", strings.Repeat(" ", tabWidthCells))
	// Then the remaining row-breaking runes (see sanitizeChatControls): a C1
	// control in tool output is read as an escape introducer by an 8-bit
	// terminal, and any control byte the renderer does NOT drop makes the
	// painted row disagree with the frame's cell model.
	line = sanitizeChatControls(line)
	wrapped := wrapCells(line, w)
	parts := strings.Split(wrapped, "\n")
	// Strip trailing empty elements caused by a trailing newline.
	// Without this, a trailing \n creates a blank visual line that
	// flickers during streaming or persists in the final output.
	for len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// buildFromPrefix rebuilds the viewport from prefixLines + the last chat line.
// All incremental updaters call this instead of the full re-wrap path.
//
// During streaming, this is the hot path called on every token batch (~32 ms).
// Only the last chat line changes, so we re-wrap just that line and splice it
// onto the cached prefixLines (viewport rows for chatLines[:len-1]) instead of
// re-splitting the entire wrapped content on every flush — the old
// SetContentMax path was O(conversation) per token batch. The max line width is
// likewise maintained incrementally (only the new last line is measured),
// skipping the O(N) cellWidth scan of the full conversation that the stock
// bubbles viewport performs. The viewport's rows ARE the rendered transcript:
// there is no second joined copy (see Model.chatLines for why).
func (m *Model) buildFromPrefix() {
	if len(m.chatLines) == 0 {
		m.maxWrappedWidth = 0
		m.lastWrapped = ""
		m.prefixLines = nil
		m.clearSelection()
		m.viewport.SetContentMax("", 0)
		return
	}
	lastParts := m.wrapLine(m.chatLines[len(m.chatLines)-1])
	lastWrapped := strings.Join(lastParts, "\n")
	m.lastWrapped = lastWrapped
	// Incremental max width: only scan the newly wrapped last line.
	for _, p := range lastParts {
		if w := cellWidth(p); w > m.maxWrappedWidth {
			m.maxWrappedWidth = w
		}
	}
	// Splice the freshly wrapped last line onto the cached prefix lines.
	lastLines := strings.Split(lastWrapped, "\n")
	vp := m.viewport.Lines()
	vp = vp[:0]
	vp = append(vp, m.prefixLines...)
	vp = append(vp, lastLines...)
	m.viewport.SetContentLines(vp, m.maxWrappedWidth)
	// The selection is deliberately NOT cleared here: appends only add rows at
	// the END, so an existing selection's row indices still address the same
	// text. Clearing on every token batch made text impossible to select while
	// a turn streamed (the drag was wiped ~30 times a second). Full rebuilds
	// (setViewportContent) still clear — there the rows are replaced.
}

// transcriptText returns the rendered transcript: the viewport's wrapped rows
// joined by newlines. It is the accessor for consumers that need the whole
// rendered text (tests, and anything that used to read the deleted
// wrappedContent copy). Cost is one O(rows) join, so callers on a hot path
// should stay on m.viewport.Lines().
func (m *Model) transcriptText() string {
	lines := m.viewport.Lines()
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// markTranscriptRendered records the agent conversation epoch the transcript
// was just rendered from, so the next reshape check
// (rebuildTranscriptIfReshaped) does not rebuild the same state again.
// Call it from every path that rebuilds the transcript from the FOCUSED
// agent's own messages.
func (m *Model) markTranscriptRendered() {
	if m.agent == nil {
		return
	}
	m.historyEpoch = m.agent.HistoryEpoch()
}

// rebuildTranscriptFrom re-renders the focused transcript from a's committed
// messages (via a SnapshotMessages, so it is safe to call once the turn
// goroutine has returned) and records the epoch it was built from. The
// per-turn stream state is reset first: chatLines is replaced wholesale, so
// any stream line index would point at the wrong line.
func (m *Model) rebuildTranscriptFrom(a *agent.Agent) {
	// The stream state is dropped unconditionally: chatLines is about to be
	// replaced wholesale, so any live line index would point at the wrong
	// line (nil agent leaves the empty transcript, same as the join path).
	m.resetStreamState(false)
	// A wholesale rebuild is a DIFFERENT document (session switch, restore,
	// fork, compaction): the selection belongs to the old one, so it is
	// dropped here rather than re-anchored by text in setViewportContent. A
	// snippet that happens to survive the reshape must not carry a highlight
	// — and a copy — from the conversation that is no longer on screen.
	m.clearSelection()
	if a == nil {
		return
	}
	m.chatLines = renderMessages(a.SnapshotMessages(), a.WorkingDir, a.CurrentModel(), a.Mode.String(), m.verbose)
	m.historyEpoch = a.HistoryEpoch()
}

// rebuildTranscriptIfReshaped rebuilds the transcript when the agent replaced
// the conversation wholesale since it was last rendered (agent.HistoryEpoch
// moved: a mid-turn auto-compaction, a restore, a fork, or a rollback).
//
// The transcript is otherwise append-only, so without this a long-lived
// session keeps every line it has ever rendered — chatLines, the viewport's
// wrapped rows (the single rendered copy) and the prompt-rail anchors — even
// though the agent's own history is compacted in place. That is unbounded
// memory growth proportional to total tokens ever produced, not to the size of
// the current conversation.
//
// It must run at a turn boundary (the turn goroutine has returned); the
// explicit /compact and session-switch paths already rebuild on their own and
// mark the epoch. Returns true when it rebuilt.
func (m *Model) rebuildTranscriptIfReshaped() bool {
	if m.agent == nil || m.agent.HistoryEpoch() == m.historyEpoch {
		return false
	}
	m.rebuildTranscriptFrom(m.agent)
	m.setViewportContent()
	// Not pinFollow: a compaction is not a user navigation event, so a
	// reader who scrolled away keeps their place (turn-end parity, see
	// handleStreamEnd).
	m.followBottom()
	return true
}

// setViewportContent performs a full re-wrap of all chatLines and rebuilds
// the incremental prefix.  Use this after window‑resize, session restore,
// mode changes, or other events that touch the whole buffer. It is not
// resize-only: every mid-line stream write (the streaming funnels route any
// chatLines mutation other than the last line here) and every round/turn-end
// reset lands here too, so the work below stays single-pass: one wrap per
// chat line, one width scan, no re-split of the joined content.
func (m *Model) setViewportContent() {
	if m.width <= 2 {
		return
	}
	// The open thinking block's chat line holds PRE-WRAPPED output (the
	// incremental cache, see streaming.go): re-wrapping it at a changed
	// width would break at the old wrap seams. Rebuild the cache at the
	// new width and rewrite the line BEFORE the re-wrap, which then
	// re-wraps already-wrapped lines idempotently (same width).
	if m.streamThinkingOpen {
		m.rebuildStreamThinkingCache()
		m.chatLines[m.streamThinkingLine] = m.streamThinkingDisplay()
	}
	var wrappedParts []string
	var lastParts []string
	// Prompt-rail anchors (web TOC parity): record where each user prompt
	// starts in the wrapped content. wrapLine is deterministic, so the
	// per-line wrap counts give the physical offsets.
	anchors := m.tocAnchors[:0]
	lineNo := 0
	for _, line := range m.chatLines {
		lastParts = m.wrapLine(line)
		wrappedParts = append(wrappedParts, lastParts...)
		if isUserPromptLine(line) {
			anchors = append(anchors, tocAnchor{line: lineNo, text: promptTextOf(line)})
		}
		lineNo += len(lastParts)
	}
	m.tocAnchors = anchors
	// Selection: KEEP it when the rows it covers still hold the same text,
	// and re-anchor it by that text when they do not (a rewritten streaming
	// line, an insert above it). This path is not reserved for wholesale
	// replacements — it runs at every round boundary, on every mid-line
	// streaming write (a growing patch diff) and on a resize — so clearing
	// unconditionally destroyed a selection the user had just made while a
	// turn streamed, with the copy still a keystroke away: "I selected text
	// and copy did nothing". Only when the text is gone or ambiguous
	// (compaction, session/session-model switch, a repeated snippet) is the
	// highlight dropped — and then the status line says so instead of the
	// next ctrl+shift+c landing on nothing.
	if sel := m.selectionAfterRebuild(wrappedParts); sel != nil {
		m.selection = sel
	} else if m.selection != nil {
		// clearSelection, not a bare nil: it also resets selectionYOff (the
		// frozen scroll offset a drag maps through), which must never outlive
		// the selection it belongs to.
		m.clearSelection()
		m.statusMsg = "Selection cleared (the transcript moved) — drag to select again"
	}
	// Full re-scan of all wrapped lines. Not actually rare: besides resize,
	// session restore, and mode changes this runs at every round and turn
	// end (streaming.go resetStreamState/handleStreamEnd) and on every
	// mid-line stream write (streaming.go routes any chatLines mutation
	// that is not the last line here).
	m.maxWrappedWidth = 0
	for _, p := range wrappedParts {
		if w := cellWidth(p); w > m.maxWrappedWidth {
			m.maxWrappedWidth = w
		}
	}
	// Publish the already-split rows directly — SetContentMax would re-split
	// them after the join above. These rows ARE the rendered transcript.
	m.viewport.SetContentLines(wrappedParts, m.maxWrappedWidth)

	// Rebuild the prefix pointing at all lines except the last. wrapLine is
	// deterministic and the width is unchanged since the loop above, so the
	// head of wrappedParts IS chatLines[:len-1]'s wrap — slice it instead of
	// re-wrapping every line a second time. prefixLines aliases the
	// viewport's line backing array (SetContentLines stores the slice
	// as-is); the pair is rebuilt together here and buildFromPrefix copies
	// from prefixLines before republishing, so the shared backing is never
	// read stale.
	if len(m.chatLines) > 1 {
		m.prefixLines = wrappedParts[:len(wrappedParts)-len(lastParts)]
	} else {
		m.prefixLines = nil
	}
	// Keep the incremental state consistent so the next buildFromPrefix
	// splices onto the right prefix.
	m.lastWrapped = strings.Join(lastParts, "\n")
	// Record the width this wrap is valid for: SetSize skips the re-wrap while
	// the width is unchanged (see Model.lastRewrapWidth).
	m.lastRewrapWidth = m.wrapWidth()
}

func (m *Model) View() tea.View {
	if !m.ready {
		return tea.NewView("Initializing...")
	}

	if m.quitting {
		return tea.NewView("")
	}

	main := m.renderMainColumn()

	// Sidebar panel (live sessions) — only when visible AND the main
	// column keeps its minimum width (mainWidth auto-hides otherwise).
	if off := m.sidebarOffsetX(); off > 0 {
		mainLines := strings.Count(main, "\n") + 1
		// joinHorizontalCells, not lipgloss.JoinHorizontal: the latter pads by
		// GRAPHEME width, so a sidebar row holding a ZWJ label (or any
		// multi-codepoint cluster) is padded wider than it paints and the
		// joined frame overflows the terminal (see joinHorizontalCells).
		main = joinHorizontalCells(m.renderSidebar(mainLines), off, main, m.mainWidth())
	}

	// Prompt rail (web TOC parity): dots + hover preview pasted into the
	// frame; a no-op unless the pointer is in the rail's trigger strip.
	main = m.applyTocOverlay(main)

	// Jump-to-latest label while the reader is parked above the live edge
	// (web parity: #scroll-bottom-btn); a no-op while following.
	main = m.applyJumpButtonOverlay(main)

	v := tea.NewView(main)
	// Mouse reporting: cell motion covers wheel scrolls and drag-selection.
	v.MouseMode = tea.MouseModeCellMotion
	// Focus reporting: tea.FocusMsg / tea.BlurMsg drive the completion
	// bell (bellIfBlurred) — it rings only while the window is blurred.
	v.ReportFocus = true

	// Modal overlay — renders on opaque background so nothing bleeds through.
	//
	// The overlay is a DIFFERENT View, but it must carry the same terminal
	// modes: returning a bare tea.NewView here dropped MouseMode (and focus
	// reporting) for as long as the modal was up, so the terminal stopped
	// sending mouse events — including the RELEASE of a drag that was in
	// flight when the modal appeared. That lost release left the selection
	// stuck in Dragging (wheel locked, next drag anchored to the old start),
	// which is one way copy silently stops working. The handler already
	// refuses to act under an overlay (handleMouseMsg), so keeping reporting
	// on is safe and keeps the terminal's modes stable across modal
	// open/close.
	if m.modal != ModalNone {
		mv := tea.NewView(renderModalOverlay(m.renderModal(), m.width, m.height))
		mv.MouseMode = v.MouseMode
		mv.ReportFocus = v.ReportFocus
		return mv
	}

	return v
}

// viewportFocusIndicator is the full divider hint painted while the viewport
// has focus. It owns the divider's right end, which the jump button yields
// to (jumpbutton.go).
const viewportFocusIndicator = " [SCROLL] Press i or Esc to return to input "

// viewportFocusIndicatorShort and viewportFocusIndicatorTag are the fallbacks
// for a narrow chat column (the sidebar takes half of it): the hint is fitted
// to the divider instead of running past the column edge, which would push the
// whole frame wider than the terminal.
var (
	viewportFocusIndicatorShort = " [SCROLL] Esc to return to input "
	viewportFocusIndicatorTag   = " [SCROLL] "
)

// dividerHint returns the longest viewport-focus hint that fits in width
// cells, truncating the tag only when even that does not fit.
func dividerHint(width int) string {
	for _, hint := range []string{viewportFocusIndicator, viewportFocusIndicatorShort, viewportFocusIndicatorTag} {
		if cellWidth(hint) <= width {
			return hint
		}
	}
	return truncateCells(viewportFocusIndicatorTag, width)
}

// renderMainColumn assembles the chat column (viewport, divider, input,
// status bar) WITHOUT the sidebar. Kept separate so the sidebar can match
// its exact row height in View.
func (m *Model) renderMainColumn() string {
	// Viewport content: use selection-aware render when selecting,
	// otherwise use the stock viewport render.
	var vpView string
	if m.selection != nil && m.selection.Active {
		vpView = m.renderViewportWithSelection()
	} else {
		vpView = m.viewport.View()
	}

	// Input band: the composer, plus — while a turn (or compaction) runs —
	// the one-row progress strip ABOVE it (steering: the composer stays
	// visible and editable while busy; Enter queues, ctrl+c interrupts).
	// SetSize budgets the band as composer + strip and takes the strip's
	// row from the VIEWPORT, so the composer keeps its rows (and its
	// position) across a turn boundary — the draft never jumps. busyStripRows
	// is the strip predicate shared with SetSize's budget: on a terminal
	// too short to hold the strip next to the composer it reports 0 and
	// the band stays composer-only, so the rendered band can never
	// disagree with the budgeted one and overflow the terminal.
	var inputArea string
	switch {
	case m.streaming:
		inputArea = m.textarea.View()
		if m.busyStripRows() > 0 {
			inputArea = m.renderProgressInput() + "\n" + inputArea
		}
	case m.compacting:
		inputArea = m.textarea.View()
		if m.busyStripRows() > 0 {
			inputArea = m.renderCompactingInput() + "\n" + inputArea
		}
	default:
		inputArea = m.textarea.View()
	}

	// Divider with focus indicator.  Cache the rendered string and only
	// rebuild when width, focus, or streaming state change. Sized to the
	// MAIN COLUMN (not the terminal): with the sidebar visible the column
	// is narrower, and an over-wide divider would grow the combined frame
	// past the terminal.
	main := m.mainWidth()
	dividerDirty := m.dividerCacheWidth != main ||
		m.dividerCacheFocus != m.focus ||
		m.dividerCacheStream != m.streaming
	if dividerDirty {
		if m.focus == FocusViewport {
			// The hint is fitted to the column FIRST: appending the full
			// indicator and truncating afterwards used to leave the divider
			// wider than the column (the frame then overflowed the terminal
			// and the inline renderer desynced), and a mid-word cut reads as
			// broken. dividerHint picks the longest hint that fits.
			hint := dividerHint(main)
			line := strings.Repeat("─", max(0, main-cellWidth(hint)))
			m.dividerCache = DividerStyle.Render(line + hint)
		} else if m.streaming {
			m.dividerCache = DimStyle.Render(strings.Repeat("─", main))
		} else {
			m.dividerCache = DividerStyle.Render(strings.Repeat("─", main))
		}
		m.dividerCacheWidth = main
		m.dividerCacheFocus = m.focus
		m.dividerCacheStream = m.streaming
	}
	divider := m.dividerCache

	// Assemble. joinVerticalCells (not lipgloss.JoinVertical) fills every row
	// to the column width in the renderer's measure: lipgloss aligns by
	// GRAPHEME width, which re-widens any row holding a multi-codepoint
	// cluster and pushes the frame past the terminal (see
	// joinVerticalCells).
	sections := []string{vpView}
	if m.showDivider() {
		sections = append(sections, divider)
	}
	sections = append(sections, inputArea, m.renderStatusBar())
	return clampFrameRows(joinVerticalCells(main, sections...), m.height)
}

// refreshSavedSessions synchronously snapshots the persisted-session
// index backing the sidebar's unified list (best-effort; errors leave the
// cache empty). Reserved for paths where no program exists yet (NewModel)
// or where a synchronous read is required (tests); runtime callers use
// requestSavedSessions, which keeps the store I/O off the Update thread.
func (m *Model) refreshSavedSessions() {
	if m.agent == nil {
		return
	}
	list, err := m.agent.SessionListAll()
	if err != nil {
		return
	}
	m.setSavedCache(list)
}

// requestSavedSessions snapshots the persisted-session index off the
// Update thread (the store List is disk I/O; it used to run inline on
// every turn end, switch, and 30 s tick). The result arrives as
// savedSessionsMsg; a stale response (an older request resolving after a
// newer one) is dropped via savedReqSeq.
//
// The snapshot is the store's FULL list (SessionListAll), not the flat
// /resume list: nested (subagent) children are a source of sidebar rows
// (see nestedRows), so a refresh that dropped them left the settled-child
// branch unreachable — a released child, an interrupted one, or a
// foreground child (which owns no live slot) never appeared in the panel.
// The flat-row pass skips children on its own (buildSidebarRows).
func (m *Model) requestSavedSessions() tea.Cmd {
	if m.agent == nil {
		return nil
	}
	a := m.agent
	m.savedReqSeq++
	seq := m.savedReqSeq
	return func() tea.Msg {
		list, err := a.SessionListAll()
		if err != nil {
			return savedSessionsMsg{seq: seq, ok: false}
		}
		return savedSessionsMsg{seq: seq, sessions: list, ok: true}
	}
}

// requestContextStats probes context usage off the Update thread and
// delivers it via the existing contextStatsMsg path. Used after
// resume/fork, where the token-count cache is cold and the synchronous
// probe would tokenize the whole restored conversation on the render
// loop. Stream-boundary callers keep the synchronous variants (the
// round-start rebase needs the value inline).
func (m *Model) requestContextStats() tea.Cmd {
	if m.agent == nil {
		return nil
	}
	a := m.agent
	// Tag the probe with the session it was requested for, on the Update
	// thread: the agent's SessionID can change in place (resume) while the
	// probe runs off-thread, and the handler drops the message once focus
	// has moved to another session.
	sid := a.SessionID
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		return contextStatsMsg{stats: a.ContextStats(ctx), sid: sid}
	}
}

// renderModalOverlay covers the main view with an opaque background block
// and centers the modal on top of it, returning exactly width×height cells.
//
// The centering is computed here, in the renderer's (wcwidth) measure, rather
// than by lipgloss.Place: Place sizes the block by GRAPHEME width, so a modal
// row holding a multi-codepoint cluster (a session label with a ZWJ emoji is
// 2 cells by grapheme and 8 by wcwidth) measures narrower than it paints and
// Place pads it out past the terminal edge — one soft-wrapped row, and the
// inline renderer's frame desyncs. Rows are also truncated to the terminal so
// an oversized modal can never overflow it (lipgloss.Place leaves oversized
// content untouched).
func renderModalOverlay(modal string, width, height int) string {
	if width <= 0 || height <= 0 {
		return ModalOverlayBackground.Render(modal)
	}
	lines := strings.Split(modal, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	boxW := blockWidth(modal)
	if boxW > width {
		boxW = width
	}
	padLeft := max(0, (width-boxW)/2)
	top := max(0, (height-len(lines))/2)
	blank := strings.Repeat(" ", width)
	rows := make([]string, height)
	for i := range rows {
		rows[i] = blank
	}
	for i, line := range lines {
		row := i + top
		if row >= height {
			break
		}
		line = truncateCells(line, width-padLeft)
		rows[row] = strings.Repeat(" ", padLeft) + line +
			strings.Repeat(" ", max(0, width-padLeft-cellWidth(line)))
	}
	// Background per row: applying the style to the whole block would re-pad
	// its lines to the block's grapheme width (see joinVerticalCells).
	for i, r := range rows {
		rows[i] = ModalOverlayBackground.Render(r)
	}
	return strings.Join(rows, "\n")
}

// refocusInput restarts the textarea cursor blink after streaming (blink ticks
// are ignored while streaming==true, so the blink loop must be restarted).
func (m *Model) refocusInput() tea.Cmd {
	if m.focus != FocusInput || m.modal != ModalNone {
		return nil
	}
	return m.textarea.Focus()
}

// bumpContextEstimate updates the status-bar context indicator with an
// approximate running total while a turn is streaming. It never reads
// a.Messages (which would race with the streaming goroutine mutating it) —
// it only combines the baseline captured in handleStreamStart with a local
// character-based estimate of text that has already safely arrived on the
// Update thread via stream messages.
func (m *Model) bumpContextEstimate(delta string) {
	if delta == "" {
		return
	}
	if m.contextEst.Base() <= 0 && m.contextStats.Snapshot.Limit <= 0 {
		// No baseline yet (e.g. first turn before any refresh) — nothing
		// meaningful to show until refreshContextStats() runs.
		return
	}
	// LiveEstimate uses the shared bytes/4 approximation internally
	// (tokenizer-free, so it stays cheap mid-stream). The exact count is
	// restored by refreshContextStats() as soon as streaming ends.
	m.contextEst.Add(delta)
	snap := m.contextStats.Snapshot
	snap.Used = m.contextEst.Used()
	if snap.Limit > 0 {
		snap.Percent = float64(snap.Used) / float64(snap.Limit)
	}
	display := m.contextStats
	display.Snapshot = snap
	if line := agent.FormatContextBrief(display); line != "" {
		m.contextLine = line + " (est.)"
	}
}

// refreshContextStats updates the status-bar context indicator immediately.
// ContextStats is safe to call concurrently with a running turn (it
// snapshots shared state under statsMu), but this unguarded variant is
// reserved for paths where a minimal snapshot is acceptable (stream end,
// error, session changes); mid-turn callers should use
// refreshContextStatsMidTurn, which never blanks the indicator.
func (m *Model) refreshContextStats() {
	if m.agent == nil {
		m.contextStats = agent.TurnContext{}
		m.contextLine = ""
		return
	}
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	stats := m.agent.ContextStats(ctx)
	m.contextStats = stats
	m.contextLine = agent.FormatContextBrief(stats)
}

// refreshContextStatsMidTurn refreshes the context indicator from the agent
// at a round boundary while a turn is streaming. ContextStats is safe to
// call concurrently with a running turn (it snapshots shared state under
// statsMu and tokenizes a clone), so this does not race the streaming
// goroutine. A minimal snapshot (e.g. the caller context was cancelled and
// ContextStats short-circuited) is not adopted, so the indicator never
// blanks out mid-turn.
func (m *Model) refreshContextStatsMidTurn() {
	if m.agent == nil {
		return
	}
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	stats := m.agent.ContextStats(ctx)
	if stats.Snapshot.Used <= 0 && stats.Snapshot.Limit <= 0 {
		return
	}
	m.contextStats = stats
	m.contextLine = agent.FormatContextBrief(stats)
}

// flushAndQuit persists any unsaved state before the program exits —
// without this, the 5 s debounce could drop the last few seconds of state.
// Clean sessions are left untouched: a forced write would re-stamp each
// session's Updated timestamp with ~now in sweep order (the focused
// session first, so it received the OLDEST stamp), reshuffling the
// saved-session list on restart — recency must keep reflecting the last
// interaction, not the quit sweep.
func (m *Model) flushAndQuit() {
	m.quitting = true
	m.flushAllSessions()
}

// flushAllSessions persists any unsaved state on the focused agent and every
// background live session. Each agent owns its persisted state and the
// debounce window is per-agent, so a session whose last turn ended (or whose
// last write failed) just before exit would otherwise lose its tail.
//
// FlushPending, not FlushSession: it writes only sessions that are DIRTY (an
// unsaved turn tail, a debounced write, or a failed write awaiting retry),
// so a clean session is left untouched and keeps its earned Updated
// timestamp — a forced write on every session re-stamped them in sweep order
// and reshuffled the saved-session list on restart (recency must reflect the
// last interaction, not the exit sweep). This is the TUI twin of the web
// ShutdownSessions / evictRuntime fix.
//
// Called by flushAndQuit (in-app quit) and by TUI.Run after the program
// returns on a context cancellation (SIGINT/SIGTERM/SIGHUP) — the signal
// exit used to skip the sweep entirely, so a dirty background session was
// lost even though the default agent was still covered by main's deferred
// FlushPending.
func (m *Model) flushAllSessions() {
	// Every continuable child is cancelled and released first: a child whose
	// host is going away has nobody to deliver to, and an unreleased child
	// would keep a turn goroutine writing while the process tears the
	// terminal down (the web host's cascade, at host scope).
	if m.spawner != nil {
		m.spawner.CancelAllChildren()
	}
	if m.agent != nil {
		m.agent.FlushPending()
	}
	if m.lives != nil {
		for _, s := range m.lives.sessions {
			if s.agent == nil || s.agent == m.agent {
				continue
			}
			s.agent.FlushPending()
		}
	}
}

// checkPersistError surfaces any pending session-save error in the status
// bar. Call from any code path that may have triggered Agent.persistSession
// (slash commands, /rename tool, etc.) so silent save failures aren't lost.
func (m *Model) checkPersistError() {
	if m.agent == nil {
		return
	}
	if err := m.agent.ConsumePersistError(); err != nil {
		m.statusMsg = fmt.Sprintf("Warning: failed to save session: %v", err)
	}
}

// bellIfBlurred rings the terminal bell while the window is NOT focused —
// the TUI equivalent of the web's desktop notifications (turn end, turn
// error, approval request). No bell while the user is looking at the
// terminal; terminals that don't report focus never blur, so they never
// bell.
func (m *Model) bellIfBlurred() {
	if !m.terminalBlurred {
		return
	}
	m.bellsRung++
	// BEL to the tty (the program's default output). A lone control
	// character interleaved with renderer frames is harmless — the
	// terminal emulates it, it never shifts the cursor. The program-nil
	// guard keeps literal-built test models quiet.
	if m.program != nil {
		fmt.Fprint(os.Stdout, "\a")
	}
}

func (m *Model) handleStreamError(err error) {
	wasStreaming := m.streaming
	m.streaming = false
	m.dismissApproval(false)
	m.clearProgress()
	m.resetStreamState(false)
	m.refreshContextStats()
	if m.agent != nil {
		if persistErr := m.agent.ConsumePersistError(); persistErr != nil {
			m.statusMsg = fmt.Sprintf("Warning: failed to save session: %v", persistErr)
		}
	}
	if err == nil {
		return
	}
	// UI cancel already printed "Cancelled." — don't duplicate context.Canceled.
	if !wasStreaming && (err == context.Canceled || strings.Contains(err.Error(), "context canceled")) {
		return
	}
	m.bellIfBlurred() // web parity: turn-error notification (cancels stay quiet)
	m.appendChatLine(ErrorStyle.Render(fmt.Sprintf("Error: %v", err)))
}

func summarizeResult(result string, success bool) string {
	trimmed := strings.TrimSpace(result)
	if trimmed == "" {
		if success {
			return "(empty)"
		}
		return "(no output)"
	}
	lines := strings.Count(trimmed, "\n") + 1
	chars := len(trimmed)
	if !success {
		first := trimmed
		if idx := strings.Index(first, "\n"); idx >= 0 {
			first = first[:idx]
		}
		if len(first) > 120 {
			first = textutil.TruncateRunes(first, 117) + "..."
		}
		return fmt.Sprintf("%s (%d chars)", first, chars)
	}
	if lines == 1 && chars <= 120 {
		return trimmed
	}
	return fmt.Sprintf("(%d lines, %d chars)", lines, chars)
}
