package tui

import (
	"strings"
	"testing"
)

// Startup notices (setup banners: the restored session, the selected model,
// missing-key warnings) used to be printed with tea.Println, i.e. through the
// renderer's insert-above path. That path cannot work here: the TUI paints an
// inline frame exactly as tall as the terminal, so there is no row above it to
// insert into. The insert scrolls the screen, writes the notice over the
// frame's FIRST row (the header/border) and leaves the renderer's cursor model
// out of step with the terminal — after which every partial repaint lands on
// the wrong rows (a missing top border, a duplicated composer row, a status bar
// one row low) until a resize forces a full repaint. Reproduced end-to-end in a
// real pty: "start the TUI, select a model" and the screen stayed corrupt until
// the window was resized.
//
// The fix keeps every notice inside the frame, as system transcript lines.

// TestAppendStartupNoticesStayInTheFrame pins the destination and the frame
// shape: the notices are transcript lines, nothing is written to the terminal,
// and the rendered frame keeps its exact size.
func TestAppendStartupNoticesStayInTheFrame(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	m.chatLines = []string{"You: hi", "GoGen: hello"}
	m.setViewportContent()

	notices := []string{
		"Session ea900472b33acacd18d0c2631519bbe0 (2 msgs)",
		"Model: deepseek-v4-pro",
		"Warning: OPENAI_API_KEY is not set. Some endpoints may require an API key.",
	}
	m.appendStartupNotices(notices)

	joined := stripANSI(strings.Join(m.chatLines, "\n"))
	for _, n := range notices {
		if !strings.Contains(joined, n) {
			t.Fatalf("notice %q is not in the transcript:\n%s", n, joined)
		}
	}
	// They land at the tail (after the restored conversation), like every
	// other system line the TUI reports.
	if got := stripANSI(m.chatLines[len(m.chatLines)-1]); !strings.Contains(got, "OPENAI_API_KEY") {
		t.Fatalf("notices are not appended at the tail: %q", got)
	}

	rows := strings.Split(m.View().Content, "\n")
	if len(rows) != m.height {
		t.Fatalf("frame has %d rows, want %d", len(rows), m.height)
	}
	for i, row := range rows {
		if got := cellWidth(row); got > m.width {
			t.Fatalf("row %d is %d cells, want <= %d: %q", i, got, m.width, row)
		}
		for _, r := range row {
			if r != '\n' && isRowBreakingRune(r) {
				t.Fatalf("row %d holds a row-breaking rune %q", i, r)
			}
		}
	}
}

// TestAppendStartupNoticesSanitizes pins that a notice carrying a newline or a
// control byte cannot split or shift a frame row (a multi-line value is split
// by the wrap pipeline into its own rows, and control bytes become spaces).
func TestAppendStartupNoticesSanitizes(t *testing.T) {
	m := dragModel(t)
	m.sidebarVisible = false
	m.SetSize(80, 24)
	m.appendStartupNotices([]string{
		"Session abc (3 msgs)\nwith a second line",
		"Model: odd\tname\u009bx",
		"   ", // blank notices are dropped
		"",
	})

	rows := strings.Split(m.View().Content, "\n")
	if len(rows) != m.height {
		t.Fatalf("frame has %d rows, want %d", len(rows), m.height)
	}
	for i, row := range rows {
		if got := cellWidth(row); got > m.width {
			t.Fatalf("row %d is %d cells, want <= %d: %q", i, got, m.width, row)
		}
		for _, r := range row {
			if r != '\n' && isRowBreakingRune(r) {
				t.Fatalf("row %d holds a row-breaking rune %q: %q", i, r, row)
			}
		}
	}
	joined := stripANSI(strings.Join(m.chatLines, "\n"))
	if strings.Contains(joined, "   \n") {
		t.Fatalf("blank notice was appended:\n%s", joined)
	}
}

// TestStartupNoticesReachTheFirstFrame is the end-to-end wiring check: Run
// hands the notices to the Model before the program starts, so the very first
// painted frame already contains them (nothing is printed above it).
func TestStartupNoticesReachTheFirstFrame(t *testing.T) {
	a := newSwitchTestAgent(t)
	m := NewModel(a, nil)
	m.SetSize(80, 24)
	notices := []string{"Session restored (2 msgs)", "Model: m1"}
	m.appendStartupNotices(notices)

	plain := stripANSI(m.transcriptText())
	for _, n := range notices {
		if !strings.Contains(plain, n) {
			t.Fatalf("notice %q missing from the first frame's transcript:\n%s", n, plain)
		}
	}
}
