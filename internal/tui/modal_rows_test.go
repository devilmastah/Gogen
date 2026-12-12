package tui

import (
	"fmt"
	"strings"
	"testing"

	"gogen/internal/agent"
)

// The bordered modal box draws exactly ONE "│ … │" row per styleLine. Every
// modal row that carries outside text — a session label (a rename may keep a
// newline), a subagent report, a queued message, an approval command/reason, a
// settings value or status line — used to be emitted verbatim, so a value with
// an embedded newline rendered its second line OUTSIDE the box (no border, no
// padding, wrong column), pushed every following row one row lower than the
// layout thought, and made clampModalRows' height budget count the wrong rows
// (the box could then be clipped by the overlay and lose its footer).
//
// splitModalRows flattens such a row to the physical rows it occupies before
// the clamp; these tests pin the invariant on the modals that interpolate
// outside text.

// assertBoxRows fails when any row of box is not a bordered box row: the top
// border, the bottom border, or a "│ … │" content row. It also requires the
// box to fit a height-row terminal (one row of margin top and bottom, as
// renderModalOverlay centers it).
func assertBoxRows(t *testing.T, label, box string, height int) {
	t.Helper()
	rows := strings.Split(box, "\n")
	if height > 0 && len(rows) > height-2 {
		t.Fatalf("%s: box is %d rows, want <= %d (the overlay would clip its footer)", label, len(rows), height-2)
	}
	for i, row := range rows {
		plain := stripANSI(row)
		switch {
		case strings.HasPrefix(plain, "╭") && strings.HasSuffix(plain, "╮"):
		case strings.HasPrefix(plain, "╰") && strings.HasSuffix(plain, "╯"):
		case strings.HasPrefix(plain, "│") && strings.HasSuffix(plain, "│"):
		default:
			t.Fatalf("%s: row %d is not a box row (content escaped the border): %q", label, i, plain)
		}
		for _, r := range plain {
			if isRowBreakingRune(r) {
				t.Fatalf("%s: row %d holds a row-breaking rune %q: %q", label, i, r, plain)
			}
		}
	}
}

// TestLiveSessionsModalKeepsBoxWithMultilineLabel is the reported shape: a
// background session renamed to a value carrying a newline (a paste) broke the
// /sessions panel's border and spilled outside the box.
func TestLiveSessionsModalKeepsBoxWithMultilineLabel(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	m.lives.Add(&agent.Agent{SessionID: "bg-newline"}, "label with\nnewline\tand tab")
	m.modal = ModalLiveSessions

	assertBoxRows(t, "live sessions", m.renderModal(), m.height)
	if plain := stripANSI(m.renderModal()); !strings.Contains(plain, "label with") {
		t.Fatalf("the label's first line disappeared:\n%s", plain)
	}
	// The footer must survive: it is the row clampModalRows preserves.
	if plain := stripANSI(m.renderModal()); !strings.Contains(plain, "esc close") {
		t.Fatalf("the footer was clipped:\n%s", plain)
	}
}

// TestSubagentsModalKeepsBoxWithMultilineReport: a child's report is
// multi-line by nature (it is the agent's final answer), and the modal
// rendered it as a single styleLine.
func TestSubagentsModalKeepsBoxWithMultilineReport(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	m.recordSubagent(subagentRecord{
		label:  "child",
		report: "line one\nline two\nline three",
	})
	m.modal = ModalSubagents

	assertBoxRows(t, "subagents", m.renderModal(), m.height)
	// Multi-line content stays readable: splitting, not flattening.
	plain := stripANSI(m.renderModal())
	for _, want := range []string{"line one", "line two", "line three"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("report line %q missing:\n%s", want, plain)
		}
	}
}

// TestQueueModalKeepsBoxWithMultilineMessage: a queued steering item is the
// user's own draft, so pasted code (newlines, tabs) is the common case.
func TestQueueModalKeepsBoxWithMultilineMessage(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	s := m.focusedSession()
	if s == nil {
		t.Fatal("no focused session")
	}
	s.queue().ForceAppend(userItem("q_1", "first queued line\nsecond queued line\twith tab"))
	m.modal = ModalQueue

	assertBoxRows(t, "queue", m.renderModal(), m.height)
}

// TestConfirmModalKeepsBoxWithControlRunes covers the confirmation dialog,
// whose body is composed from a session label.
func TestConfirmModalKeepsBoxWithControlRunes(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	m.confirmText = "Delete session \"odd\rlabel\"?\nIts history goes away."
	m.modal = ModalConfirm

	assertBoxRows(t, "confirm", m.renderModal(), m.height)
}

// TestSplitModalRows pins the helper's contract directly: embedded newlines
// become rows (a trailing newline is a terminator, not a blank row), other
// row-breaking runes become spaces, and the row's style flags survive.
func TestSplitModalRows(t *testing.T) {
	rows := splitModalRows([]styleLine{
		{text: "one"},
		{text: "two\nthree\n"},
		{text: "tab\there"},
		{text: "cr\rhere", highlight: true},
		{text: "styled\nline", preStyled: true},
	})
	want := []styleLine{
		{text: "one"},
		{text: "two"},
		{text: "three"},
		{text: "tab here"},
		{text: "cr here", highlight: true},
		{text: "styled", preStyled: true},
		{text: "line", preStyled: true},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("splitModalRows:\n got %v\nwant %v", rows, want)
	}

	// The common case allocates nothing and returns the slice as-is.
	in := []styleLine{{text: "clean"}, {text: "rows"}}
	if out := splitModalRows(in); &out[0] != &in[0] {
		t.Fatal("splitModalRows must return the input slice when nothing needs splitting")
	}
}
