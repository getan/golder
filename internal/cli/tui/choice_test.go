package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/judge"
)

func testChoiceRequest() agenttool.AskUserRequest {
	return agenttool.AskUserRequest{
		Question: "How should I tag the Lark release?",
		Options: []agenttool.AskUserOption{
			{Label: "lark-v1.5.73", Description: "marker tag only"},
			{Label: "v1.6.22", Description: "release tag and build"},
		},
	}
}

// awaitChoice reads one choice answer or fails after a timeout, so a wiring
// bug fails the test instead of hanging.
func awaitChoice(t *testing.T, ch chan agenttool.AskUserAnswer) agenttool.AskUserAnswer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(2 * time.Second):
		t.Fatal("no choice delivered to the waiting tool call")
		return agenttool.AskUserAnswer{}
	}
}

// pressChoiceKey feeds one key press through Update and returns the new model.
func pressChoiceKey(t *testing.T, m Model, msg tea.KeyPressMsg) Model {
	t.Helper()
	next, _ := m.Update(msg)
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", next)
	}
	return got
}

func TestChoiceCardShowsQuestionOptionsAndOther(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)
	view := m.approvalView(100)
	for _, want := range []string{
		"How should I tag the Lark release?",
		"lark-v1.5.73", "marker tag only",
		"v1.6.22", "release tag and build",
		"Other", "type a different answer",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("choice card missing %q:\n%s", want, view)
		}
	}
	if len(m.approval.rows) != 3 {
		t.Fatalf("rows = %d, want 2 options + Other", len(m.approval.rows))
	}
}

// TestChoiceCardMandatoryAndDigitSelects: Esc must not dismiss the card and
// unrelated keys must not leak into the composer; a digit picks its option.
func TestChoiceCardMandatoryAndDigitSelects(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if !m.approval.active {
		t.Fatal("Esc must not dismiss the mandatory choice card")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Esc answered the choice: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if !m.approval.active || m.input.Value() != "" {
		t.Fatalf("unrelated key leaked or closed the card: active=%t input=%q", m.approval.active, m.input.Value())
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	ans := awaitChoice(t, reply)
	if ans.Index != 1 || ans.Label != "v1.6.22" || ans.Custom {
		t.Fatalf("answer = %+v, want option 2 (v1.6.22)", ans)
	}
	if m.approval.active {
		t.Error("the card must close after an option is picked")
	}
}

func TestChoiceCardArrowAndEnterSelect(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	ans := awaitChoice(t, reply)
	if ans.Index != 1 || ans.Label != "v1.6.22" {
		t.Fatalf("answer = %+v, want option 2", ans)
	}
	if m.approval.active {
		t.Error("the card must close after Enter")
	}
}

// TestChoiceCardOtherAcceptsTypedAnswer: selecting Other keeps the card open
// as a text input; Enter sends the typed answer as a custom result.
func TestChoiceCardOtherAcceptsTypedAnswer(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'o', Text: "o"})
	if !m.approval.active || !m.approval.choiceTyping {
		t.Fatal("Other must keep the card open in typing mode")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Other answered before any text was typed: %+v", ans)
	default:
	}
	view := m.approvalView(100)
	for _, want := range []string{"Type your answer", "Enter to send"} {
		if !strings.Contains(view, want) {
			t.Errorf("typing view missing %q:\n%s", want, view)
		}
	}
	for _, r := range "lark-1.5.73!" {
		m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if m.approval.choiceDraft != "lark-1.5.73" {
		t.Fatalf("draft = %q after typing and backspace", m.approval.choiceDraft)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	ans := awaitChoice(t, reply)
	if !ans.Custom || ans.Index != -1 || ans.Label != "lark-1.5.73" {
		t.Fatalf("answer = %+v, want the custom typed text", ans)
	}
	if m.approval.active {
		t.Error("the card must close after the typed answer is sent")
	}
}

// TestChoiceCardOtherBlankEscAndResume locks the Other-input rules: blank
// Enter does not answer, Esc returns to the option list without closing the
// card, and the draft survives a trip back to the list.
func TestChoiceCardOtherBlankEscAndResume(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)

	// Enter on the highlighted Other row enters typing too (two downs).
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.approval.selected != 2 {
		t.Fatalf("selected = %d, want the Other row", m.approval.selected)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.choiceTyping {
		t.Fatal("Enter on the Other row must open the text input")
	}
	// Blank Enter keeps the input open and sends nothing.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.active || !m.approval.choiceTyping {
		t.Fatal("blank Enter must keep the Other input open")
	}
	select {
	case ans := <-reply:
		t.Fatalf("blank answer was sent: %+v", ans)
	default:
	}
	// Type, then Esc returns to the option list (card stays open).
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if !m.approval.active || m.approval.choiceTyping || m.approval.kind != "choice" {
		t.Fatal("Esc must return from Other input to the option list, not close the card")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Esc sent an answer: %+v", ans)
	default:
	}
	// The Other row is still highlighted; Enter resumes with the draft kept.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.choiceTyping || m.approval.choiceDraft != "x" {
		t.Fatalf("resumed typing = %v draft %q, want true/\"x\"", m.approval.choiceTyping, m.approval.choiceDraft)
	}
	for _, r := range " maybe " {
		m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	ans := awaitChoice(t, reply)
	if !ans.Custom || ans.Label != "x maybe" {
		t.Fatalf("answer = %+v, want the trimmed custom text", ans)
	}
}

func TestChoiceRequestMsgOpensCardAndKeepsPumpArmed(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	m.runCh = make(chan tea.Msg, 4)
	reply := make(chan agenttool.AskUserAnswer, 1)
	next, cmd := m.Update(choiceRequestMsg{req: testChoiceRequest(), reply: reply})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("choiceRequestMsg must keep the event reader armed while the card asks")
	}
	if !m.approval.active || m.approval.kind != "choice" {
		t.Fatal("choiceRequestMsg must open the choice card")
	}
}

func TestQueuedChoiceOpensAfterApproval(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	m.runCh = make(chan tea.Msg, 4)
	approvalReply := make(chan judge.ApprovalAnswer, 1)
	next, _ := m.Update(approvalRequestMsg{req: testApprovalRequest(), reply: approvalReply})
	m = next.(Model)

	choiceReply := make(chan agenttool.AskUserAnswer, 1)
	next, cmd := m.Update(choiceRequestMsg{req: testChoiceRequest(), reply: choiceReply})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("a queued choice must keep the event pump armed")
	}
	if len(m.approvalQueue) != 1 {
		t.Fatalf("queued requests = %d, want 1", len(m.approvalQueue))
	}
	select {
	case ans := <-choiceReply:
		t.Fatalf("the choice was answered while an approval was open: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if a := awaitAnswer(t, approvalReply); !a.Approve || a.Always {
		t.Fatalf("approval answer = %+v, want approve once", a)
	}
	if !m.approval.active || m.approval.kind != "choice" {
		t.Fatalf("queued choice should open next: active=%t kind=%q", m.approval.active, m.approval.kind)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: '1', Text: "1"})
	ans := awaitChoice(t, choiceReply)
	if ans.Index != 0 || ans.Label != "lark-v1.5.73" {
		t.Fatalf("choice answer = %+v, want option 1", ans)
	}
}

func TestQueuedChoiceReleasedWhenRunEnds(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	m.runCh = make(chan tea.Msg, 4)
	approvalReply := make(chan judge.ApprovalAnswer, 1)
	next, _ := m.Update(approvalRequestMsg{req: testApprovalRequest(), reply: approvalReply})
	m = next.(Model)
	choiceReply := make(chan agenttool.AskUserAnswer, 1)
	next, _ = m.Update(choiceRequestMsg{req: testChoiceRequest(), reply: choiceReply})
	m = next.(Model)

	got, _ := m.Update(runEndMsg{})
	m = got.(Model)
	if m.approval.active {
		t.Error("the dialog must close when the run ends")
	}
	select {
	case ans := <-choiceReply:
		if ans.Index != -1 || ans.Custom {
			t.Fatalf("released choice = %+v, want unanswered", ans)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a queued choice must be released when the run ends")
	}
	if len(m.approvalQueue) != 0 {
		t.Errorf("queue must be drained, has %d", len(m.approvalQueue))
	}
}

func TestRunSessionAskUserBlocksUntilPick(t *testing.T) {
	s := &runSession{approvalCh: make(chan tea.Msg, 1)}
	req := testChoiceRequest()
	go func() {
		msg, ok := (<-s.approvalCh).(choiceRequestMsg)
		if !ok {
			return
		}
		msg.reply <- agenttool.AskUserAnswer{Index: 1, Label: "v1.6.22"}
	}()
	ans, err := s.askUser(context.Background(), req)
	if err != nil {
		t.Fatalf("askUser: %v", err)
	}
	if ans.Index != 1 || ans.Label != "v1.6.22" || ans.Custom {
		t.Fatalf("answer = %+v, want option 2", ans)
	}
}

func TestRunSessionAskUserCustomAndUnanswered(t *testing.T) {
	s := &runSession{approvalCh: make(chan tea.Msg, 1)}
	go func() {
		msg := (<-s.approvalCh).(choiceRequestMsg)
		msg.reply <- agenttool.AskUserAnswer{Index: -1, Label: "something else", Custom: true}
	}()
	ans, err := s.askUser(context.Background(), testChoiceRequest())
	if err != nil || !ans.Custom || ans.Label != "something else" {
		t.Fatalf("custom answer = %+v, err %v", ans, err)
	}
	// Index -1 without Custom is "not answered", not a blank custom answer.
	go func() {
		msg := (<-s.approvalCh).(choiceRequestMsg)
		msg.reply <- agenttool.AskUserAnswer{Index: -1}
	}()
	if _, err := s.askUser(context.Background(), testChoiceRequest()); err == nil {
		t.Fatal("an unanswered choice must return an error")
	}
	// No UI channel: fail immediately instead of blocking.
	if _, err := (&runSession{}).askUser(context.Background(), testChoiceRequest()); err == nil {
		t.Fatal("askUser without an approval channel must fail")
	}
}
