package tui

// Ctrl+L: jump to the newest todo card and center it. The plan is the one piece
// of a long transcript that sits above the live tail, so Ctrl+E (jump to
// bottom) cannot reach it.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// ctrlL is the Ctrl+L key press; the shared keyPress helper predates this
// binding and builds only the keys the model tests needed.
func ctrlL() tea.KeyPressMsg { return tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl} }

// todoJumpFixture builds a model with a long transcript, a todo card somewhere
// above, and enough trailing content that the card is off screen at the bottom.
func todoJumpFixture(t *testing.T, todoIndex, total int) Model {
	t.Helper()
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 16})
	for i := 0; i < total; i++ {
		if i == todoIndex {
			card := &toolCard{name: "todo", input: todoCallInput(), state: cardRunning, expanded: true}
			m.transcript.addToolCard(card)
			continue
		}
		m.transcript.addSystem(fmt.Sprintf("log line %d with enough text to occupy a row", i))
	}
	m.transcript.follow = true
	m.transcript.reflow()
	m.transcript.jumpToBottom()
	return m
}

// TestCtrlLFocusesLatestTodoCard pins the core behavior: the newest todo card
// ends up vertically centered, the transcript stops following the tail, and a
// later todo wins over an earlier one.
func TestCtrlLFocusesLatestTodoCard(t *testing.T) {
	m := todoJumpFixture(t, 3, 80)
	// A second, newer plan: Ctrl+L must land on this one.
	latest := &toolCard{name: "todo", input: todoCallInput(), state: cardSuccess, expanded: true}
	m.transcript.addToolCard(latest)
	for i := 0; i < 20; i++ {
		m.transcript.addSystem(fmt.Sprintf("after plan %d", i))
	}
	m.transcript.reflow()
	m.transcript.jumpToBottom()

	if m.transcript.follow == false {
		// jumpToBottom leaves follow true; the fixture is only checking setup.
		t.Fatal("precondition: transcript should start pinned to the bottom")
	}
	next, _ := m.Update(ctrlL())
	m = next.(Model)

	if m.transcript.follow {
		t.Fatal("Ctrl+L must clear stick-to-bottom so the plan stays in view")
	}
	span, ok := m.transcript.cardSpans[latest]
	if !ok {
		t.Fatalf("newest todo card has no rendered span; spans=%d", len(m.transcript.cardSpans))
	}
	h := m.transcript.vp.Height()
	off := m.transcript.vp.YOffset()
	mid := (span[0] + span[1]) / 2
	if mid < off || mid >= off+h {
		t.Fatalf("todo card mid line %d outside viewport [%d,%d)", mid, off, off+h)
	}
	// Centered means the card's middle sits within a row or two of the middle.
	want := off + h/2
	if d := mid - want; d < -2 || d > 2 {
		t.Fatalf("todo card mid line %d, want about viewport middle %d", mid, want)
	}
}

// TestCtrlLWithoutTodoIsNoOp: no todo card, no movement and no swallowed key
// semantics (the editor keeps its binding).
func TestCtrlLWithoutTodoIsNoOp(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 16})
	for i := 0; i < 80; i++ {
		m.transcript.addSystem(fmt.Sprintf("line %d", i))
	}
	m.transcript.jumpToBottom()
	before := m.transcript.vp.YOffset()

	next, _ := m.Update(ctrlL())
	m = next.(Model)

	if got := m.transcript.vp.YOffset(); got != before {
		t.Fatalf("Ctrl+L without a todo card moved the viewport %d -> %d", before, got)
	}
	if !m.transcript.follow {
		t.Fatal("Ctrl+L without a todo card must not clear stick-to-bottom")
	}
}

// TestTodoHintOnlyWhenFarAbove pins the corner hint: it stays away while the
// plan is visible or merely one screen up, appears once the card is genuinely
// out of reach (todoHintScreens), and does not re-pop on the next heartbeat.
func TestTodoHintOnlyWhenFarAbove(t *testing.T) {
	m := todoJumpFixture(t, 3, 120)
	if m.todoHintVisible() {
		t.Fatal("hint must not show while pinned to the bottom")
	}
	m.transcript.follow = false
	span, _ := m.transcript.todoSpan()
	// One screen above the card is still a wheel flick away: no hint.
	m.transcript.vp.SetYOffset(span[0] + m.transcript.vp.Height())
	if m.transcript.todoFarAbove() {
		t.Fatal("a card one screen above is not far enough")
	}
	// Two screens up is the threshold.
	m.transcript.vp.SetYOffset(span[0] + 2*m.transcript.vp.Height())
	if got := m.transcript.todoScreensAbove(); got < todoHintScreens {
		t.Fatalf("two screens above measured as %d screens", got)
	}
	if !m.transcript.todoFarAbove() {
		t.Fatal("a card two screens above should be far above")
	}
	m = apply(t, m, unseenWatchMsg{gen: m.unseenWatchGen})
	if !m.todoHintVisible() {
		t.Fatal("a card two screens above should raise the hint")
	}
	block := stripANSI(m.toastBlock())
	if !strings.Contains(block, "Ctrl+L") {
		t.Fatalf("hint does not name the key: %q", block)
	}
	// Not on the very next heartbeat: the repeat interval is measured in tens
	// of seconds, and 250ms later is not one of them.
	m.todoHintUntil = time.Time{}
	m.todoHintNotifiedAt = time.Now()
	m = apply(t, m, unseenWatchMsg{gen: m.unseenWatchGen})
	if !m.todoHintUntil.IsZero() {
		t.Fatal("the hint must not re-pop before its repeat interval elapses")
	}
}

// TestTodoHintRepeatTightensWithDistance pins the schedule: no hint below the
// threshold, then progressively shorter waits as the plan falls further behind.
// The rule is "frequency by need", not a fixed nag.
func TestTodoHintRepeatTightensWithDistance(t *testing.T) {
	below := todoHintIntervalFor(todoHintScreens - 1)
	if below != 0 {
		t.Fatalf("below the threshold the interval must be 0, got %s", below)
	}
	var prev time.Duration
	for screens := todoHintScreens; screens <= 20; screens++ {
		got := todoHintIntervalFor(screens)
		if got <= 0 {
			t.Fatalf("%d screens above produced no interval", screens)
		}
		if prev != 0 && got > prev {
			t.Fatalf("interval grew with distance: %d screens -> %s, previous %s", screens, got, prev)
		}
		prev = got
	}
	if todoHintIntervalFor(20) >= todoHintIntervalFor(todoHintScreens) {
		t.Fatal("far away must repeat more often than just past the threshold")
	}
}

// TestTodoHintHidesOnJump: Ctrl+L scrolls to the card, so the hint must not
// linger, and the card is then on screen so todoFarAbove is false.
func TestTodoHintHidesOnJump(t *testing.T) {
	m := todoJumpFixture(t, 3, 120)
	m.transcript.follow = false
	m.transcript.vp.SetYOffset(m.transcript.vp.TotalLineCount() - 1)
	m = apply(t, m, unseenWatchMsg{gen: m.unseenWatchGen})
	if !m.todoHintVisible() {
		t.Fatal("precondition: hint should be visible")
	}
	next, _ := m.Update(ctrlL())
	m = next.(Model)
	if m.todoHintVisible() || m.transcript.todoFarAbove() {
		t.Fatal("after Ctrl+L the card is on screen, so the hint must be gone")
	}
	// Returning to the bottom also resets the repeat clock, so a fresh
	// scroll-away shows the hint immediately rather than waiting out an old
	// interval.
	m.clearUnseenNotice()
	if !m.todoHintNotifiedAt.IsZero() {
		t.Fatal("clearing the notice must reset the repeat clock")
	}
}
