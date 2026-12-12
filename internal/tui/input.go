package tui

import (
	"fmt"
	"strings"

	"gogen/internal/agent"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

// pasteStartMarker is the bracketed-paste start sequence (CSI 200~).
//
// The input decoder normally consumes it and emits paste events, so finding it
// INSIDE a PasteMsg means the decoder was already collecting an unterminated
// paste: after a paste start every event is appended to its paste buffer and
// only the end marker (CSI 201~) clears it. A very large paste can lose that
// end marker — the tty input queue overruns, or a terminal's "paste N lines?"
// confirmation aborts the write after its start marker — and from then on
// nothing reaches the app until some later paste's end marker arrives. That
// later paste is delivered as ONE PasteMsg holding the stale buffer, then the
// marker, then the text the user just pasted, so keeping only the text after
// the LAST marker recovers the paste instead of inserting stale bytes as
// garbage (and, because its end marker arrives, it also un-sticks the decoder).
const pasteStartMarker = "\x1b[200~"

// recoverStuckPaste strips the stale prefix of a paste that was captured after
// a lost paste end marker (see pasteStartMarker). Ordinary content — including
// a literal "200~" without the ESC — is returned unchanged.
func recoverStuckPaste(content string) string {
	if i := strings.LastIndex(content, pasteStartMarker); i >= 0 {
		return content[i+len(pasteStartMarker):]
	}
	return content
}

// handlePasteMsg inserts pasted (bracketed-paste) text into the composer.
//
// A paste arrives as its own message type, not as a KeyPressMsg, so it never
// reached handleInputKey. It used to fall through to the textarea update at the
// end of handleMsg, which is gated on `!(streaming || compacting)`: while a
// turn or a compaction ran, the composer still accepted typing but every paste
// was dropped silently — the composer looked editable and paste did nothing.
// A paste is text input, so it now follows the typed-text rules instead: a
// modal swallows it, a paste while the transcript has focus moves focus back to
// the composer (the same rule the printable-character fallback in
// handleViewportKey uses), and a running turn is allowed because Enter queues
// the message.
//
// The sidebar swallows a paste only while it is actually rendered: on a narrow
// terminal it auto-hides and focus can stay on it, and handleKeyMsg falls back
// to the composer for that case (see the FocusSidebar branch) — a paste must
// take the same path or typing works there and pasting silently does not.
func (m *Model) handlePasteMsg(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if m.modal != ModalNone {
		return m, nil
	}
	switch {
	case m.focus == FocusViewport:
		m.focus = FocusInput
	case m.focus == FocusSidebar && m.sidebarOffsetX() == 0:
		m.focus = FocusInput
	}
	if m.focus != FocusInput {
		return m, nil
	}
	text := recoverStuckPaste(msg.Content)
	if text == "" {
		return m, nil
	}
	// Pasted text is input, so it clears the transient status line exactly like
	// a key press does (see handleKeyMsg).
	m.statusMsg = ""
	var cmd tea.Cmd
	m.textarea, cmd = m.textarea.Update(tea.PasteMsg{Content: text})
	return m, tea.Batch(cmd, m.textarea.Focus())
}

// handleInputKey dispatches key events when the input textarea has focus.
func (m *Model) handleInputKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m2, cmd, ok := m.handleInputHelpKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleVerboseKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleCancelOrQuitKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleSubmitKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleHistoryUpKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleHistoryDownKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleInputCompletionKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleDeleteForwardKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleEscapeKey(msg); ok {
		return m2, cmd
	}
	if m2, cmd, ok := m.handleInputScrollKey(msg); ok {
		return m2, cmd
	}
	// Pass all other keys to textarea (it handles editing, word nav, kill, etc.)
	var cmd tea.Cmd
	m.textarea, cmd = m.textarea.Update(msg)
	return m, cmd
}

// handleInputScrollKey scrolls the transcript while the composer has focus,
// so pgup/pgdn/home/end work without the esc-into-viewport dance. pgup/pgdn
// page the transcript unconditionally — the textarea's own pgup/pgdn only
// page the cursor around a ≤8-row composer, a far smaller win. home/end
// jump to the transcript top/bottom only while the composer is EMPTY: with
// a draft they keep their documented textarea meaning (line start/end).
func (m *Model) handleInputScrollKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	switch msg.String() {
	case "pgup":
		m.viewport.PageUp()
	case "pgdown":
		m.viewport.PageDown()
	case "home", "end":
		if strings.TrimSpace(m.textarea.Value()) != "" {
			return m, nil, false
		}
		if msg.String() == "home" {
			m.viewport.GotoTop()
		} else {
			m.viewport.GotoBottom()
		}
	default:
		return m, nil, false
	}
	m.viewportScrolledByUser()
	return m, nil, true
}

// handleInputHelpKey opens the help modal on F1 in any mode (but NOT "?" — that
// is a printable character).
func (m *Model) handleInputHelpKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// F1 opens help in any mode (but NOT ? — that's a printable character)
	if key.Matches(msg, m.keys.Help) {
		m.modal = ModalHelp
		return m, nil, true
	}
	// ctrl+q opens the queued-messages modal (per-item cancel — steering),
	// any time input has focus, busy or idle.
	if key.Matches(msg, m.keys.QueueModal) {
		m.queueCursor = 0
		m.modal = ModalQueue
		return m, nil, true
	}
	return m, nil, false
}

func (m *Model) handleVerboseKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Global: verbose toggle
	if key.Matches(msg, m.keys.Verbose) {
		m.verbose = !m.verbose
		return m, nil, true
	}
	return m, nil, false
}

// handleCancelKey handles ctrl+c: cancel a running turn, cancel a running
// /compact, or quit when idle. Shared by input, viewport, and sidebar
// focus — the three copy-pasted variants diverged (the input variant
// cleared m.streaming immediately while the others didn't), which is how
// the cancel-then-resubmit race hid. The turn-epoch guard (liveSession.
// turnSeq) makes clearing the mirror immediately safe: the superseded
// turn's stragglers are dropped by seq.
func (m *Model) handleCancelKey() (tea.Model, tea.Cmd, bool) {
	if m.streaming {
		m.streaming = false
		m.clearProgress()
		// Cancel the underlying LLM stream. The session's flags stay set
		// until its attributed terminal arrives; if a newer turn has
		// started by then, the epoch guard drops that terminal.
		m.cancelActiveStream()
		m.resetStreamState(false)
		// Interrupt semantics (documented decision, ticket #78): the
		// user's own queued steering messages are cleared with the turn —
		// "stop what you're doing". SYSTEM deliveries are machine
		// bookkeeping (job notices, subagent reports) whose loss strands
		// the delivery machinery, so they keep draining.
		dropped := 0
		if s := m.focusedSession(); s != nil {
			dropped = s.clearUserSteer()
		}
		if dropped > 0 {
			m.appendChatLine(SystemStyle.Render(fmt.Sprintf("Cancelled — %d queued message(s) removed.", dropped)))
		} else {
			m.appendChatLine(SystemStyle.Render("Cancelled."))
		}
		m.applyComposerPlaceholder()
		m.relayout()
		// refocusInput is a no-op outside input focus (viewport/sidebar
		// stay where they are).
		return m, m.refocusInput(), true
	}
	if m.compacting {
		// Cancel the FOCUSED session's compaction (m.compacting is its
		// mirror); a background session's compaction is left running.
		if s := m.focusedSession(); s != nil {
			s.compactUserCancelled = true
			if s.compactCancel != nil {
				s.compactCancel()
			}
			s.compacting = false
			s.compactCancel = nil
		}
		m.compacting = false
		m.appendChatLine(SystemStyle.Render("Compact cancelled."))
		// This branch clears the mirror itself, so it owns the compaction
		// boundary bookkeeping handleCompactResultMsg performs: hand the
		// strip's reserved row back to the composer and flip the
		// placeholder. Skipping it left the band a row short (SetSize
		// budgeted the strip, nothing renders it) — the frame came out one
		// row SHORTER than the terminal until the next relayout, and the
		// composer kept the queued-turn placeholder.
		m.applyComposerPlaceholder()
		m.relayout()
		return m, nil, true
	}
	m.flushAndQuit()
	return m, tea.Quit, true
}

func (m *Model) handleCancelOrQuitKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Cancel turn (ctrl+c) or quit
	if key.Matches(msg, m.keys.CancelTurn) {
		return m.handleCancelKey()
	}
	return m, nil, false
}

func (m *Model) handleSubmitKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Submit (enter)
	if key.Matches(msg, m.keys.Submit) {
		input := strings.TrimRight(m.textarea.Value(), "\n")
		if strings.TrimSpace(input) == "" {
			// Empty composer: with a message queued, Enter is the quick "send
			// now" (the web's queued-bubble button) instead of the no-op it
			// has always been here — see sendQueuedNowOnEmptySubmit.
			m.sendQueuedNowOnEmptySubmit()
			return m, nil, true
		}

		// Busy (a turn running, a compaction in flight, or a cancelled turn
		// still unwinding — see submitBusy): the composer is NOT locked —
		// steering. Plain text is QUEUED (FIFO, delivered as the next user
		// turn when the in-flight one ends); /queue opens the management
		// modal; the session commands that never rebind the busy agent run
		// (see the /new and busyFocusCommand branches below); the rest are
		// refused with a hint (they would rebind the session or rewrite
		// history mid-turn). A running /compact also queues: the drain waits
		// for it (drainDeliveries gates on both m.streaming and
		// m.compacting).
		if m.submitBusy() {
			trimmed := strings.TrimSpace(input)
			// History bookkeeping: queued text is typed input.
			m.appendInputHistory(input)

			if trimmed == "queue" || trimmed == "/queue" {
				m.queueCursor = 0
				m.modal = ModalQueue
				m.textarea.Reset()
				return m, m.textarea.Focus(), true
			}
			// /new mid-turn: SPAWN a fresh live session instead of rebinding
			// the streaming agent in place. cmdSession's /new path resets
			// Messages on the agent the turn's goroutine is still appending to
			// (that in-place rebind is what the refusal below guards against —
			// see rebindBlockReason), but the spawn path is safe at any time
			// (web: the sidebar's New button; TUI: n / /open). The busy
			// session keeps its turn running under its own agent — and its
			// queued steering items with it — and stays in the sessions panel,
			// so switching back is a sidebar click or /switch away.
			// Single-session hosts (no workspace to spawn through) keep the
			// refusal.
			if isNewSessionCommand(trimmed) && m.workspace != nil && m.lives != nil {
				m.textarea.Reset()
				cmd := m.openNewLiveSession("")
				m.appendChatLine(SystemStyle.Render("Switch back with /switch or the sessions panel."))
				return m, tea.Batch(cmd, m.textarea.Focus()), true
			}
			// Switching between live sessions mid-turn (web parity: the other
			// pane stays focusable while one streams). busyFocusCommand admits
			// only the commands that never rebind the busy agent — /switch,
			// /open, and the resume family (a live target is FOCUSED, a saved
			// one SPAWNED; only a non-current delete is allowed) — so the
			// running turn keeps going in the background and its row in the
			// sessions panel brings it back.
			if m.busyFocusCommand(trimmed) {
				if handled, quit, cmd := m.dispatchCommand(input); handled {
					m.textarea.Reset()
					if quit {
						return m, cmd, true
					}
					return m, tea.Batch(cmd, m.textarea.Focus()), true
				}
			}
			if isBusyCommand(trimmed) {
				m.statusMsg = "Busy — commands wait for the idle state; Enter queues plain text."
				return m, nil, true
			}
			cmd := m.enqueueSteer(input)
			m.textarea.Reset()
			return m, tea.Batch(cmd, m.textarea.Focus()), true
		}

		// Add to history
		m.appendInputHistory(input)

		// Check if it's a command
		if handled, quit, cmd := m.dispatchCommand(input); handled {
			m.textarea.Reset()
			if quit {
				return m, cmd, true
			}
			return m, tea.Batch(cmd, m.textarea.Focus()), true
		}

		// Send to agent
		cmd := m.submitUserInput(input)
		m.textarea.Reset()
		return m, tea.Batch(cmd, m.textarea.Focus()), true
	}
	return m, nil, false
}

// maxInputHistory bounds the ↑/↓ prompt history. Entries are whole prompts
// (which may be large pastes), so an unbounded slice would grow for the life
// of the process on a long-lived session.
const maxInputHistory = 500

// appendInputHistory records one submitted prompt (or queued steering text)
// in the ↑ history, skipping an immediate duplicate, and keeps the list
// within maxInputHistory by dropping the oldest entries. historyIdx is reset
// to the end so the next ↑ starts from the newest entry.
func (m *Model) appendInputHistory(s string) {
	if n := len(m.inputHistory); n == 0 || m.inputHistory[n-1] != s {
		m.inputHistory = append(m.inputHistory, s)
		if over := len(m.inputHistory) - maxInputHistory; over > 0 {
			// In-place shift, oldest first (dst index is always below src).
			m.inputHistory = append(m.inputHistory[:0], m.inputHistory[over:]...)
		}
	}
	m.historyIdx = len(m.inputHistory)
}

func (m *Model) handleHistoryUpKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// History navigation
	if key.Matches(msg, m.keys.HistoryUp) {
		if len(m.inputHistory) == 0 {
			return m, nil, true
		}
		if m.historyIdx == len(m.inputHistory) {
			m.historyDraft = m.textarea.Value()
		}
		if m.historyIdx > 0 {
			m.historyIdx--
			m.textarea.Reset()
			m.textarea.SetValue(m.inputHistory[m.historyIdx])
			m.textarea.CursorEnd()
		}
		return m, m.textarea.Focus(), true
	}
	return m, nil, false
}

func (m *Model) handleHistoryDownKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if key.Matches(msg, m.keys.HistoryDown) {
		if m.historyIdx >= len(m.inputHistory) {
			return m, nil, true
		}
		m.historyIdx++
		if m.historyIdx == len(m.inputHistory) {
			m.textarea.Reset()
			m.textarea.SetValue(m.historyDraft)
		} else {
			m.textarea.Reset()
			m.textarea.SetValue(m.inputHistory[m.historyIdx])
		}
		m.textarea.CursorEnd()
		return m, m.textarea.Focus(), true
	}
	return m, nil, false
}

func (m *Model) handleInputCompletionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Tab completion
	if key.Matches(msg, m.keys.Completion) {
		line := m.textarea.Value()
		if prefix, arg, ok := agent.ResumeLinePrefix(line); ok {
			completions := m.agent.ResumeArgCompletions(arg)
			if len(completions) == 0 {
				return m, nil, true
			}
			if len(completions) == 1 {
				newArg := completions[0]
				if newArg == "del" {
					newArg = "del "
				}
				m.textarea.Reset()
				m.textarea.SetValue(prefix + newArg)
				m.textarea.CursorEnd()
				return m, m.textarea.Focus(), true
			}
			cp := agent.LongestCommonPrefix(completions)
			if len(cp) > len(arg) {
				m.textarea.Reset()
				m.textarea.SetValue(prefix + cp)
				m.textarea.CursorEnd()
				return m, m.textarea.Focus(), true
			}
			// Show completion modal
			m.completions = completions
			m.completionIdx = 0
			m.completionLine = line
			m.modal = ModalCompletion
			return m, nil, true
		}
		if completions := agent.SlashCommandCompletions(line, false, true); len(completions) > 0 {
			if len(completions) == 1 {
				m.textarea.Reset()
				m.textarea.SetValue(completions[0] + " ")
				m.textarea.CursorEnd()
				return m, m.textarea.Focus(), true
			}
			cp := agent.LongestCommonPrefix(completions)
			trimmed := strings.TrimRight(line, " \t")
			if len(cp) > len(trimmed) {
				m.textarea.Reset()
				m.textarea.SetValue(cp)
				m.textarea.CursorEnd()
				return m, m.textarea.Focus(), true
			}
			m.completions = completions
			m.completionIdx = 0
			m.completionLine = line
			m.modal = ModalCompletion
			return m, nil, true
		}
		return m, nil, true
	}
	return m, nil, false
}

func (m *Model) handleDeleteForwardKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Ctrl+D on empty line = quit
	if key.Matches(msg, m.keys.DeleteForward) {
		val := strings.TrimSpace(m.textarea.Value())
		if val == "" {
			m.cancelActiveStream()
			m.cancelCompactForQuit()
			m.dismissApproval(false)
			m.flushAndQuit()
			return m, tea.Quit, true
		}
	}
	return m, nil, false
}

func (m *Model) handleEscapeKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Escape to focus viewport
	if msg.String() == "esc" {
		m.focus = FocusViewport
		m.clearSelection()
		m.textarea.Blur()
		return m, nil, true
	}
	return m, nil, false
}

// handleViewportKey dispatches key events when the viewport has focus.
func (m *Model) handleViewportKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Help: F1 or ?
	if key.Matches(msg, m.keys.Help) || msg.String() == "?" {
		m.modal = ModalHelp
		return m, nil
	}

	// Cancel turn / compact or quit (shared handler; stays on viewport
	// focus — refocusInput is a no-op here).
	if key.Matches(msg, m.keys.CancelTurn) {
		_, cmd, _ := m.handleCancelKey()
		return m, cmd
	}

	// Focus back to input
	switch msg.String() {
	case "i", "enter":
		m.clearSelection()
		m.focus = FocusInput
		return m, m.textarea.Focus()
	case "esc":
		m.clearSelection()
		m.focus = FocusInput
		return m, m.textarea.Focus()
	case "tab":
		// Keyboard access to the sessions panel (web parity is mouse;
		// tab is the keyboard entry point). Tab is unused in viewport
		// focus — in input focus it stays completion.
		m.focus = FocusSidebar
		m.sidebarCursor = m.sidebarFocusedRow()
		return m, nil
	}

	// [ / ] jump to the previous/next user prompt — the prompt rail's
	// keyboard access (the web is mouse-only; the brackets follow the
	// sidebar's bracket-key convention). No target → fall through and
	// type the bracket like any other printable.
	if msg.String() == "[" || msg.String() == "]" {
		if m.tocJumpNext(msg.String() == "]") {
			return m, nil
		}
	}

	// Viewport scrolling — MUST run before the printable fall-through
	// below: j/k/g/G are printable ASCII, and the typing check would
	// steal them (while it came first, the vi-scroll keys were dead code
	// and the documented "j/k scroll" binding typed into the input).
	// Each case records the follow state: scrolling up detaches from the
	// live edge (streaming tokens stop re-pinning), returning to the
	// bottom re-attaches.
	switch msg.String() {
	case "up", "k":
		m.viewport.LineUp(1)
		m.viewportScrolledByUser()
		return m, nil
	case "down", "j":
		m.viewport.LineDown(1)
		m.viewportScrolledByUser()
		return m, nil
	case "pgup":
		m.viewport.PageUp()
		m.viewportScrolledByUser()
		return m, nil
	case "pgdown", "ctrl+f":
		m.viewport.PageDown()
		m.viewportScrolledByUser()
		return m, nil
	case "home", "g":
		m.viewport.GotoTop()
		m.viewportScrolledByUser()
		return m, nil
	case "end", "G":
		m.viewport.GotoBottom()
		m.viewportScrolledByUser()
		return m, nil
	}

	// Ctrl+U half page up (in viewport mode)
	if key.Matches(msg, m.keys.ViewportHalfUp) {
		m.viewport.HalfPageUp()
		m.viewportScrolledByUser()
		return m, nil
	}
	// Ctrl+D half page down (in viewport mode)
	if key.Matches(msg, m.keys.ViewportHalfDown) {
		m.viewport.HalfPageDown()
		m.viewportScrolledByUser()
		return m, nil
	}

	// Any other printable character switches to input and passes the
	// character through.
	// v2: check the key code with no modifiers (v1's Runes field is gone;
	// ctrl/alt-modified letters carry the same Code but must not type text).
	if c := msg.Code; c >= 32 && c < 127 && msg.Mod == 0 {
		m.focus = FocusInput
		focusCmd := m.textarea.Focus()
		var updateCmd tea.Cmd
		m.textarea, updateCmd = m.textarea.Update(msg)
		return m, tea.Batch(focusCmd, updateCmd)
	}

	return m, nil
}
