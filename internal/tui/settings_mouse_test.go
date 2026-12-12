package tui

// Pointer + render regression tests for the settings panel
// (settings_modal.go handleSettingsMouse and the table in settings.go).
// Assertions are on OBSERVABLE state only: the workspace runtime overlay, the
// settings* fields and the handler's return value.

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"gogen/internal/config"
)

func settingsOverlay(m *Model) config.Config { return m.workspace.GetRuntimeConfig() }

func settingsValue(m *Model, row settingsRow) string {
	cfg := settingsOverlay(m)
	return row.get(&cfg)
}

// settingsOrigin recovers the centered overlay origin the way
// handleSettingsMouse does: measure the rendered box, not the layout.
func settingsOrigin(m *Model) (int, int) {
	modal := m.renderSettingsModal()
	return (m.width - blockWidth(modal)) / 2, (m.height - lipgloss.Height(modal)) / 2
}

func settingsRowY(rowAt map[int]int, rowIdx int) int {
	for y, idx := range rowAt {
		if idx == rowIdx {
			return y
		}
	}
	return -1
}

// settingsClickRow left-presses a row's value column.
func settingsClickRow(m *Model, rowY int) bool {
	ox, oy := settingsOrigin(m)
	return m.handleSettingsMouse(mouseEvent{
		x: ox + 3 + settingsValueX, y: oy + 1 + rowY, button: tea.MouseLeft, kind: mousePress,
	})
}

// settingsRestoreRow puts a row back where the sub-test found it: the flag rows
// write process-global variables, so a leak would follow the test binary.
func settingsRestoreRow(t *testing.T, m *Model, rowIdx int, raw string) {
	t.Helper()
	row := settingsTable[rowIdx]
	cfg := m.settingsRuntimeConfig()
	row.set(&cfg, raw)
	m.storeSettingsRuntimeConfig(cfg)
	applySetting(newSettingsHost(m), row.key, &cfg)
}

func settingsInAllowed(allowed []string, v string) bool {
	for _, a := range allowed {
		if strings.EqualFold(v, a) {
			return true
		}
	}
	return false
}

// TestSettingsEveryRowCycles drives every row through its own editing model: a
// full cycle for the cyclable kinds, the clamping bounds for the numeric kinds
// and editor open/cancel for the typed kinds.
func TestSettingsEveryRowCycles(t *testing.T) {
	for i := range settingsTable {
		row := settingsTable[i]
		t.Run(row.key, func(t *testing.T) {
			defer func() { // a panic must fail THIS row, with a readable message
				if r := recover(); r != nil {
					t.Fatalf("%s panicked: %v", row.key, r)
				}
			}()
			m := settingsTestModel(t)
			idx := openSettingsRow(t, m, row.key)
			initial := settingsValue(m, row)
			defer settingsRestoreRow(t, m, idx, initial)

			switch row.kind {
			case settingsOnOff, settingsEnum:
				if len(row.allowed) < 2 {
					t.Fatalf("%s: %d allowed values", row.key, len(row.allowed))
				}
				// An unset value renders as the FIRST entry, so one press moves it.
				if !settingsInAllowed(row.allowed, initial) {
					m.handleSettingsKey(keyMsg("right"))
					if got := settingsValue(m, row); got == initial {
						t.Fatalf("%s: right on the unset value did not move", row.key)
					}
				}
				start := settingsValue(m, row)
				if !settingsInAllowed(row.allowed, start) {
					t.Fatalf("%s: %q not in %v", row.key, start, row.allowed)
				}
				seen := map[string]bool{}
				prev := start
				for k := 0; k < len(row.allowed); k++ {
					m.handleSettingsKey(keyMsg("right"))
					got := settingsValue(m, row)
					if !settingsInAllowed(row.allowed, got) || got == prev || m.settingsStatus != "" {
						t.Fatalf("%s: right %d -> %q (prev %q, status %q)",
							row.key, k+1, got, prev, m.settingsStatus)
					}
					seen[got], prev = true, got
				}
				if prev != start || len(seen) != len(row.allowed) {
					t.Fatalf("%s: cycle ended at %q (want %q) after %d/%d values",
						row.key, prev, start, len(seen), len(row.allowed))
				}
				m.handleSettingsKey(keyMsg("left"))
				if got := settingsValue(m, row); !settingsInAllowed(row.allowed, got) {
					t.Fatalf("%s: left -> %q not in %v", row.key, got, row.allowed)
				}

			case settingsInt, settingsFloat:
				if row.key == "codeIndexChunkOverlap" {
					// Overlap is COUPLED to code_index_chunk_lines: the config
					// clamps overlap to < lines (NormalizeCodeIndexChunk), so a
					// step past lines-1 snaps the value back and the generic
					// monotonic bound walk cannot apply. Pin the invariant the
					// coupling guarantees instead.
					for n := 0; n < 220; n++ {
						m.handleSettingsKey(keyMsg("right"))
						cfg := m.workspace.GetRuntimeConfig()
						lines, overlap := cfg.CodeIndexChunk()
						if overlap < 0 || overlap >= lines {
							t.Fatalf("%s: overlap %d is not < lines %d after %d presses",
								row.key, overlap, lines, n+1)
						}
					}
					return
				}
				step := row.step
				if row.kind == settingsInt && step < 1 {
					step = 1
				} else if step <= 0 {
					step = 0.05
				}
				parse := func(s string) float64 {
					if row.kind == settingsInt {
						n, err := strconv.Atoi(strings.TrimSpace(s))
						if err != nil {
							t.Fatalf("%s: %q is not an int: %v", row.key, s, err)
						}
						return float64(n)
					}
					f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
					if err != nil {
						t.Fatalf("%s: %q is not a float: %v", row.key, s, err)
					}
					return f
				}
				presses := int((row.max-row.min)/step) + 10 // enough to cross the range
				for _, dir := range []int{+1, -1} {
					key, bound := "right", row.max
					if dir < 0 {
						key, bound = "left", row.min
					}
					prev := parse(settingsValue(m, row))
					for n := 0; n < presses; n++ {
						m.handleSettingsKey(keyMsg(key))
						v := parse(settingsValue(m, row))
						if v < row.min || v > row.max || (v-prev)*float64(dir) < 0 {
							t.Fatalf("%s: %s %d -> %v (prev %v, range [%v,%v])",
								row.key, key, n+1, v, prev, row.min, row.max)
						}
						prev = v
					}
					if prev != bound {
						t.Fatalf("%s: %d %s presses ended at %v, want the bound %v",
							row.key, presses, key, prev, bound)
					}
					// One press PAST the bound must not move the value.
					m.handleSettingsKey(keyMsg(key))
					if v := parse(settingsValue(m, row)); v != bound {
						t.Fatalf("%s: stepping past %v moved to %v", row.key, bound, v)
					}
				}

			default: // settingsText, settingsSecret
				before := settingsValue(m, row)
				m.handleSettingsKey(keyMsg("enter"))
				if m.settingsEdit == nil || m.settingsEdit.rowIdx != idx {
					t.Fatalf("%s: enter did not open the editor on row %d", row.key, idx)
				}
				m.handleSettingsKey(keyMsg("esc"))
				if m.settingsEdit != nil {
					t.Fatalf("%s: esc did not close the editor", row.key)
				}
				if got := settingsValue(m, row); got != before {
					t.Fatalf("%s: esc changed %q -> %q", row.key, before, got)
				}
			}

			if m.settingsCursor != idx {
				t.Fatalf("%s: editing moved the cursor to %d", row.key, m.settingsCursor)
			}
		})
	}
}

// TestSettingsEveryRowRenders pins that every row can be seen: the window
// follows the cursor and the pinned box stays rectangular and inside the
// terminal (a box that grows with its content desyncs the inline renderer).
func TestSettingsEveryRowRenders(t *testing.T) {
	for i := range settingsTable {
		row := settingsTable[i]
		t.Run(row.key, func(t *testing.T) {
			m := settingsTestModel(t)
			openSettingsRow(t, m, row.key)

			modal := m.renderSettingsModal()
			plain := stripANSI(modal)
			// "> " + padded label names both the row and its cursor position.
			if want := "> " + padCells(row.label, settingsLabelCol); !strings.Contains(plain, want) {
				t.Fatalf("%s is not the selected line %q:\n%s", row.key, want, plain)
			}
			wantW := min(settingsInnerWidth, m.width-6) + 2
			if got := blockWidth(modal); got != wantW {
				t.Fatalf("box width = %d, want the pinned %d", got, wantW)
			}
			narrowest := wantW
			for _, line := range strings.Split(modal, "\n") {
				w := cellWidth(line)
				if w > m.width || w > wantW {
					t.Fatalf("line is %d cells (terminal %d, box %d): %q",
						w, m.width, wantW, stripANSI(line))
				}
				narrowest = min(narrowest, w)
			}
			if wantW-narrowest > 1 {
				t.Fatalf("line widths vary by %d cells inside a pinned box", wantW-narrowest)
			}
		})
	}
}

// TestSettingsMouseEveryVisibleRow clicks every entry the hit-test map offers
// and demands the cursor land on that exact table row, on a roomy AND a short
// terminal: settingsVisibleRows reserves the chrome so no rendered row is
// remapped by clampModalRows, and this is the guard that a click still selects
// what the user sees.
func TestSettingsMouseEveryVisibleRow(t *testing.T) {
	for _, size := range []struct {
		name string
		w, h int
	}{{"100x40", 100, 40}, {"80x20", 80, 20}} {
		t.Run(size.name, func(t *testing.T) {
			for i := range settingsTable {
				row := settingsTable[i]
				t.Run(row.key, func(t *testing.T) {
					m := settingsTestModel(t)
					m.width, m.height = size.w, size.h
					m.openSettings()
					m.settingsCursor = i
					m.renderSettingsModal() // park the window on the cursor's row
					_, rowAt, _ := m.settingsContent()
					rowY := settingsRowY(rowAt, i)
					if rowY < 0 {
						t.Fatalf("%s is not in the window that follows its cursor", row.key)
					}
					// Park the cursor on another VISIBLE row (one that keeps the
					// window still) so a successful click shows up as a move.
					sentinel := -1
					for _, idx := range rowAt {
						if idx != i {
							sentinel = idx
							break
						}
					}
					if sentinel < 0 {
						t.Fatal("window holds no other row to park the cursor on")
					}
					m.settingsCursor = sentinel

					if !settingsClickRow(m, rowY) {
						t.Fatalf("press on %s at y=%d was not consumed", row.key, rowY)
					}
					if m.settingsCursor != i {
						t.Fatalf("press on %s selected %d, want %d", row.key, m.settingsCursor, i)
					}
				})
			}
		})
	}
}

// TestSettingsMouseHover pins the pointer highlight: it tracks the row under the
// pointer, clears on the border/blank rows and outside the box, and never edits.
func TestSettingsMouseHover(t *testing.T) {
	m := settingsTestModel(t)
	m.openSettings()
	before := settingsOverlay(m)
	_, rowAt, _ := m.settingsContent()
	if len(rowAt) < 2 {
		t.Fatalf("window holds %d rows, want several", len(rowAt))
	}

	for y, idx := range rowAt {
		ox, oy := settingsOrigin(m)
		if !m.handleSettingsMouse(mouseEvent{x: ox + 3 + settingsValueX, y: oy + 1 + y, kind: mouseMotion}) {
			t.Fatalf("motion over %s was not consumed", settingsTable[idx].key)
		}
		if m.settingsHover != idx+1 {
			t.Fatalf("hover over %s = %d, want %d", settingsTable[idx].key, m.settingsHover, idx+1)
		}
	}

	// Top border (relY -1) and the title's blank line (relY 1) are inside the
	// box but carry no row: the highlight must go away, not stick.
	for _, relY := range []int{-1, 1} {
		m.settingsHover = 42
		ox, oy := settingsOrigin(m)
		if !m.handleSettingsMouse(mouseEvent{x: ox + 3, y: oy + 1 + relY, kind: mouseMotion}) {
			t.Fatalf("motion inside the box at relY=%d was not consumed", relY)
		}
		if m.settingsHover != 0 {
			t.Fatalf("hover = %d after motion at relY=%d, want 0", m.settingsHover, relY)
		}
	}

	m.settingsHover = 42
	if m.handleSettingsMouse(mouseEvent{x: 0, y: 0, kind: mouseMotion}) {
		t.Fatal("motion outside the box was consumed")
	}
	if m.settingsHover != 0 {
		t.Fatalf("hover = %d after leaving the box, want 0", m.settingsHover)
	}
	if m.settingsCursor != 0 || m.settingsDirty {
		t.Fatalf("hover moved the cursor (%d) or marked the panel dirty", m.settingsCursor)
	}
	if after := settingsOverlay(m); !reflect.DeepEqual(before, after) {
		t.Fatal("hovering changed the runtime config overlay")
	}
}

// TestSettingsMouseChips clicks each value chip of an enum row and demands the
// overlay take exactly that value; a second click must be a no-op (a chip is
// not a toggle).
func TestSettingsMouseChips(t *testing.T) {
	for _, key := range []string{"commandSafety", "commandSandbox", "webSearchBackend", "preserveReasoning"} {
		t.Run(key, func(t *testing.T) {
			m := settingsTestModel(t)
			idx := openSettingsRow(t, m, key)
			row := settingsTable[idx]
			defer settingsRestoreRow(t, m, idx, settingsValue(m, row))

			_, rowAt, spans := m.settingsContent()
			rowY := settingsRowY(rowAt, idx)
			if rowY < 0 {
				t.Fatalf("%s is not rendered", key)
			}
			chips := spans[idx]
			if len(chips) != len(row.allowed) {
				t.Fatalf("%s: %d chips for %d allowed values", key, len(chips), len(row.allowed))
			}
			ox, oy := settingsOrigin(m)
			for ci, chip := range chips {
				if chip.value != row.allowed[ci] {
					t.Fatalf("%s: chip %d is %q, want %q", key, ci, chip.value, row.allowed[ci])
				}
				ev := mouseEvent{x: ox + 3 + chip.x0, y: oy + 1 + rowY, button: tea.MouseLeft, kind: mousePress}
				for click := 1; click <= 2; click++ {
					if !m.handleSettingsMouse(ev) {
						t.Fatalf("%s: click %d on chip %q was not consumed", key, click, chip.value)
					}
					if got := settingsValue(m, row); got != chip.value || m.settingsStatus != "" {
						t.Fatalf("%s: click %d on chip %q applied %q (status %q)",
							key, click, chip.value, got, m.settingsStatus)
					}
				}
			}
		})
	}
}

// TestSettingsMouseWheelBounds pins the wheel's clamping, consumption AND its
// independence from the cursor: the window must survive a render (the cursor
// clamp used to snap it back, so the wheel barely moved) and every key press
// re-anchors it on the cursor.
func TestSettingsMouseWheelBounds(t *testing.T) {
	m := settingsTestModel(t)
	m.width, m.height = 100, 30
	m.openSettings()

	rows := settingsDisplayRows()
	visible := m.settingsVisibleRows()
	maxScroll := len(rows) - visible
	if maxScroll <= 0 {
		t.Fatalf("a %dx%d terminal shows the whole %d-row list", m.width, m.height, len(rows))
	}

	wheel := func(button tea.MouseButton) bool {
		ox, oy := settingsOrigin(m)
		return m.handleSettingsMouse(mouseEvent{
			x: ox + 3 + settingsValueX, y: oy + 1 + 2, button: button, kind: mouseWheelEvent,
		})
	}
	// The cursor stays on the first row the whole time: the wheel must not
	// depend on it, and a RENDER between notches must not undo the scroll.
	for i := 0; i < 2*len(rows); i++ {
		if !wheel(tea.MouseWheelDown) {
			t.Fatalf("wheel down %d was not consumed", i+1)
		}
		if i%3 == 0 {
			m.renderSettingsModal()
		}
	}
	if m.settingsScroll != maxScroll {
		t.Fatalf("scroll = %d after wheel down, want the last window %d (a render must not snap it back)",
			m.settingsScroll, maxScroll)
	}
	if !wheel(tea.MouseWheelDown) || m.settingsScroll != maxScroll {
		t.Fatalf("wheel past the last window: scroll = %d, want %d", m.settingsScroll, maxScroll)
	}

	for i := 0; i < 2*len(rows); i++ {
		if !wheel(tea.MouseWheelUp) {
			t.Fatalf("wheel up %d was not consumed", i+1)
		}
		if i%3 == 0 {
			m.renderSettingsModal()
		}
	}
	if m.settingsScroll != 0 {
		t.Fatalf("scroll = %d after wheel up, want 0", m.settingsScroll)
	}
	if !wheel(tea.MouseWheelUp) || m.settingsScroll != 0 {
		t.Fatalf("wheel above the top: scroll = %d, want 0", m.settingsScroll)
	}

	// A key press re-anchors the window on the cursor: scroll down freely, then
	// press "down" and require the cursor's display row to be visible.
	m.settingsScrollFree = true
	m.settingsScroll = maxScroll
	m.handleSettingsKey(keyMsg("down"))
	if m.settingsScrollFree {
		t.Fatal("a key press must clear the wheel's free-scroll mode")
	}
	_, rowAt, _ := m.settingsContent()
	if settingsRowY(rowAt, m.settingsCursor) < 0 {
		t.Fatalf("after a key press the cursor (row %q, display %d) is outside the window at scroll %d",
			settingsTable[m.settingsCursor].key, settingsDisplayIndex(settingsDisplayRows(), m.settingsCursor), m.settingsScroll)
	}

	// A wheel outside the box belongs to the covered chat: pass through.
	if m.handleSettingsMouse(mouseEvent{x: 0, y: 0, button: tea.MouseWheelDown, kind: mouseWheelEvent}) {
		t.Fatal("wheel outside the box was consumed")
	}
	if m.settingsScrollFree {
		t.Fatal("a wheel outside the box must not take over the window")
	}
}

// TestSettingsMouseReleaseAndDragPassthrough pins the pass-through contract with
// handleMouseMsg: release and drag-motion are NEVER consumed, so an in-flight
// text selection still finalizes and tracks under the open overlay.
func TestSettingsMouseReleaseAndDragPassthrough(t *testing.T) {
	m := settingsTestModel(t)
	idx := openSettingsRow(t, m, "commandSafety")

	_, rowAt, _ := m.settingsContent()
	rowY := settingsRowY(rowAt, idx)
	if rowY < 0 {
		t.Fatalf("%s is not rendered", settingsTable[idx].key)
	}
	before := settingsOverlay(m)
	ox, oy := settingsOrigin(m)
	x, y := ox+3+settingsValueX, oy+1+rowY

	t.Run("release over a row falls through", func(t *testing.T) {
		if m.handleSettingsMouse(mouseEvent{x: x, y: y, button: tea.MouseLeft, kind: mouseRelease}) {
			t.Fatal("release over a row was consumed (a drag could never finalize)")
		}
		if m.settingsCursor != idx || m.settingsDirty {
			t.Fatalf("release moved the cursor to %d or dirtied the panel", m.settingsCursor)
		}
		if after := settingsOverlay(m); !reflect.DeepEqual(before, after) {
			t.Fatal("release changed the runtime config overlay")
		}
	})

	t.Run("drag motion falls through", func(t *testing.T) {
		m.selection = &SelectionState{Active: true, Dragging: true, StartX: 1, StartY: rowY, EndX: x, EndY: y}
		defer func() { m.selection = nil }()

		m.settingsHover = 7
		if m.handleSettingsMouse(mouseEvent{x: x, y: y, kind: mouseMotion}) {
			t.Fatal("motion during a drag was consumed (the highlight would freeze)")
		}
		if m.settingsHover != 7 {
			t.Fatalf("hover = %d during a drag pass-through, want it untouched", m.settingsHover)
		}
		if after := settingsOverlay(m); !reflect.DeepEqual(before, after) {
			t.Fatal("drag motion changed the runtime config overlay")
		}

		// The same coordinates WITHOUT a drag are the panel's: Dragging is the
		// guard, not the coordinates.
		m.selection.Dragging = false
		if !m.handleSettingsMouse(mouseEvent{x: x, y: y, kind: mouseMotion}) {
			t.Fatal("motion without a drag was not consumed by the panel")
		}
		if m.settingsHover != idx+1 {
			t.Fatalf("hover = %d after motion without a drag, want %d", m.settingsHover, idx+1)
		}
	})
}

// TestSettingsKeyboardMouseParity pins that both input paths agree: "right" and
// a click on the next chip land on the same value (numeric rows compare against
// settingsStep). Each half gets a FRESH model so nothing leaks between them.
func TestSettingsKeyboardMouseParity(t *testing.T) {
	for _, key := range []string{"commandSafety", "webFetch", "maxToolResultBytes", "compactThreshold"} {
		t.Run(key, func(t *testing.T) {
			idx := settingsRowIndex(key)
			if idx < 0 {
				t.Fatalf("no settings row for %q", key)
			}
			row := settingsTable[idx]

			kb := settingsTestModel(t)
			openSettingsRow(t, kb, key)
			start := settingsValue(kb, row)
			defer settingsRestoreRow(t, kb, idx, start)

			kb.handleSettingsKey(keyMsg("right"))
			keyValue := settingsValue(kb, row)

			if row.kind != settingsOnOff && row.kind != settingsEnum {
				if want := settingsStep(row, start, +1); keyValue != want {
					t.Fatalf("%s from %q: right -> %q, settingsStep -> %q", key, start, keyValue, want)
				}
				return
			}

			mouse := settingsTestModel(t)
			openSettingsRow(t, mouse, key)
			_, rowAt, spans := mouse.settingsContent()
			rowY := settingsRowY(rowAt, idx)
			if rowY < 0 {
				t.Fatalf("%s is not rendered", key)
			}
			// The chip "right" moves to: the current value's chip, or the
			// default (first) chip when the overlay is unset.
			cur := 0
			for i, a := range row.allowed {
				if strings.EqualFold(start, a) {
					cur = i
					break
				}
			}
			next := (cur + 1) % len(row.allowed)
			chips := spans[idx]
			if next >= len(chips) {
				t.Fatalf("%s: only %d chips, cannot click chip %d", key, len(chips), next)
			}
			ox, oy := settingsOrigin(mouse)
			if !mouse.handleSettingsMouse(mouseEvent{
				x: ox + 3 + chips[next].x0, y: oy + 1 + rowY, button: tea.MouseLeft, kind: mousePress,
			}) {
				t.Fatalf("%s: chip %q click was not consumed", key, chips[next].value)
			}
			if got := settingsValue(mouse, row); got != keyValue {
				t.Fatalf("%s from %q: right -> %q, clicking the next chip (%q) -> %q",
					key, start, keyValue, chips[next].value, got)
			}
		})
	}
}
