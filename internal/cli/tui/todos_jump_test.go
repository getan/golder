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

// TestTodoHintOnlyWhenFarAbove pins the corner hint: it appears only when the
// newest todo card is at least one screen above the view, at most once per
// scroll-away period, and never while pinned to the bottom.
func TestTodoHintOnlyWhenFarAbove(t *testing.T) {
	m := todoJumpFixture(t, 3, 120)
	if m.todoHintVisible() {
		t.Fatal("hint must not show while pinned to the bottom")
	}
	// Scrolled up but still within a screen of the card: no hint.
	m.transcript.follow = false
	span, _ := m.transcript.todoSpan()
	m.transcript.vp.SetYOffset(span[0] + 2)
	if m.transcript.todoFarAbove() {
		t.Fatal("a card within the same screen is not far above")
	}
	// Scroll far past it, then run one watch tick.
	m.transcript.vp.SetYOffset(m.transcript.vp.TotalLineCount() - 1)
	m = apply(t, m, unseenWatchMsg{gen: m.unseenWatchGen})
	if !m.todoHintVisible() {
		t.Fatal("a card at least a screen above should raise the hint")
	}
	block := stripANSI(m.toastBlock())
	if !strings.Contains(block, "Ctrl+L") {
		t.Fatalf("hint does not name the key: %q", block)
	}
	// The hint is one-shot per scroll-away period: clear it and tick again.
	m.todoHintUntil = time.Time{}
	m.unseenNotified = false
	m = apply(t, m, unseenWatchMsg{gen: m.unseenWatchGen})
	if !m.todoHintUntil.IsZero() {
		t.Fatal("the hint must not re-pop in the same scroll-away period")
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
}
