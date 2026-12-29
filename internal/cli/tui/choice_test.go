package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/ui"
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
	if m.approval.selected != -1 {
		t.Fatalf("selected = %d, want no pre-selected option", m.approval.selected)
	}
	plain := stripANSI(view)
	if strings.Contains(plain, "✓") {
		t.Fatalf("active choice card must not show an answered checkmark:\n%s", plain)
	}
	for _, want := range []string{"○ lark-v1.5.73", "○ v1.6.22", "○ Other — type a different answer"} {
		if !strings.Contains(plain, want) {
			t.Errorf("active choice card missing unselected marker %q:\n%s", want, plain)
		}
	}
}

// TestChoiceCardMandatoryAndDigitSelects: Esc must not dismiss the card and
// unrelated keys must not leak into the composer; a digit selects an option,
// and Enter confirms it. Enter with no selection must not submit the default.
func TestChoiceCardMandatoryAndDigitSelects(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.active {
		t.Fatal("Enter with no selection must keep the mandatory choice card open")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Enter with no selection answered the choice: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if !m.approval.active {
		t.Fatal("Esc must not dismiss the mandatory choice card")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Esc answered the choice: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if !m.approval.active || m.input.Value() != "" {
		t.Fatalf("unrelated key leaked or closed the card: active=%t input=%q", m.approval.active, m.input.Value())
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	if !m.approval.active || m.approval.selected != 1 {
		t.Fatalf("digit selection = active:%t selected:%d, want active row 1",
			m.approval.active, m.approval.selected)
	}
	select {
	case ans := <-reply:
		t.Fatalf("digit answered before Enter: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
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
	if m.approval.selected != 0 {
		t.Fatalf("first Down selected %d, want first row 0", m.approval.selected)
	}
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

// TestChoiceCardTypingStartsOtherAndPreservesComposerDraft pins Codex parity:
// typing while the option list is focused switches into the free-form answer
// instead of dropping the keystroke, while the real composer draft stays put.
func TestChoiceCardTypingStartsOtherAndPreservesComposerDraft(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.input.SetValue("existing composer draft")
	m.openChoice(testChoiceRequest(), reply)

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if !m.approval.active || !m.approval.choiceTyping || m.approval.choiceDraft != "x" {
		t.Fatalf("typing on options did not open Other: active=%t typing=%t draft=%q",
			m.approval.active, m.approval.choiceTyping, m.approval.choiceDraft)
	}
	if got := m.input.Value(); got != "existing composer draft" {
		t.Fatalf("typing leaked into composer: %q", got)
	}
	select {
	case ans := <-reply:
		t.Fatalf("typing answered before Enter: %+v", ans)
	default:
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if m.approval.choiceDraft != "xy" {
		t.Fatalf("choice draft = %q, want xy", m.approval.choiceDraft)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if ans := awaitChoice(t, reply); !ans.Custom || ans.Label != "xy" {
		t.Fatalf("typed answer = %+v, want custom xy", ans)
	}
	if got := m.input.Value(); got != "existing composer draft" {
		t.Fatalf("composer draft = %q after answer, want it preserved", got)
	}
}

// TestChoiceCardEnterNeverQueuesExistingDraft pins the modal contract while a
// run is active: the composer cursor is hidden, Enter only acts on the card
// (and needs an explicit selection first), and the existing draft is neither
// queued nor replaced.
func TestChoiceCardEnterNeverQueuesExistingDraft(t *testing.T) {
	m := NewModel(Options{})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	m.running = true
	m.input.SetValue("draft before ask")
	reply := make(chan agenttool.AskUserAnswer, 1)
	m.openChoice(testChoiceRequest(), reply)
	m.relayout()

	if m.approval.selected != -1 {
		t.Fatalf("selected = %d, want no pre-selected row", m.approval.selected)
	}
	if m.View().Cursor != nil {
		t.Fatal("composer cursor is still visible while the choice card owns the keyboard")
	}
	frame := stripANSI(m.View().Content)
	if strings.Contains(frame, "✓") {
		t.Fatalf("question frame shows a confirmation checkmark before confirmation:\n%s", frame)
	}
	if !strings.Contains(frame, "Answer the dialog above to continue") {
		t.Fatalf("paused composer hint missing:\n%s", frame)
	}

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.active {
		t.Fatal("Enter without selection closed the choice card")
	}
	select {
	case ans := <-reply:
		t.Fatalf("Enter without selection answered: %+v", ans)
	default:
	}
	if got := m.input.Value(); got != "draft before ask" {
		t.Fatalf("draft changed on Enter: %q", got)
	}
	if got := m.steerQ.snapshot(); len(got) != 0 {
		t.Fatalf("Enter queued the composer draft: %q", got)
	}

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if ans := awaitChoice(t, reply); ans.Index != 0 || ans.Label != "lark-v1.5.73" {
		t.Fatalf("confirmed answer = %+v, want the first option", ans)
	}
	if m.approval.active {
		t.Fatal("card stayed open after Enter confirmation")
	}
	if got := m.input.Value(); got != "draft before ask" {
		t.Fatalf("composer draft = %q after answering, want it preserved", got)
	}
	if got := m.steerQ.snapshot(); len(got) != 0 {
		t.Fatalf("answering queued the composer draft: %q", got)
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

// TestChoiceCardOtherAnchorsIMEAtDraftEnd: the Other text field must report the
// real terminal cursor at the end of the visible draft, with CJK width included,
// so the IME candidate window follows the typing position instead of an old
// hardware-cursor location.
func TestChoiceCardOtherAnchorsIMEAtDraftEnd(t *testing.T) {
	next, _ := NewModel(Options{}).Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m := next.(Model)
	reply := make(chan agenttool.AskUserAnswer, 1)
	m.openChoice(testChoiceRequest(), reply)
	m.relayout()

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'n', Text: "n"})
	for _, r := range "你好" {
		m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if !m.approval.choiceTyping || m.approval.choiceDraft != "n你好" {
		t.Fatalf("draft = %q, typing=%t, want n你好", m.approval.choiceDraft, m.approval.choiceTyping)
	}

	view := m.View()
	if view.Cursor == nil {
		t.Fatal("Other input must attach the real terminal cursor for the IME anchor")
	}
	draftRow := -1
	for i, line := range strings.Split(view.Content, "\n") {
		if strings.HasPrefix(stripANSI(line), "› n你好") {
			draftRow = i
			break
		}
	}
	if draftRow < 0 {
		t.Fatalf("Other draft line missing from view:\n%s", stripANSI(view.Content))
	}
	if view.Cursor.Position.Y != draftRow {
		t.Errorf("cursor Y = %d, want draft row %d", view.Cursor.Position.Y, draftRow)
	}
	if want := 2 + ui.Width("n你好"); view.Cursor.Position.X != want {
		t.Errorf("cursor X = %d, want %d at the end of the CJK draft", view.Cursor.Position.X, want)
	}
	if strings.Contains(view.Content, "▏") {
		t.Errorf("fake block cursor remained in the Other input:\n%s", view.Content)
	}
}

func TestChoiceCardOtherReceivesPastedText(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  tea.Msg
	}{
		{"bracketed paste", tea.PasteMsg{Content: "https://golder-cli.pages.dev"}},
		{"clipboard response", tea.ClipboardMsg{Content: "https://golder-cli.pages.dev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := make(chan agenttool.AskUserAnswer, 1)
			m := NewModel(Options{})
			m.input.SetValue("existing composer draft")
			m.openChoice(testChoiceRequest(), reply)
			m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'o', Text: "o"})
			m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: '是', Text: "是这个 "})
			next, cmd := m.Update(tc.msg)
			m = next.(Model)
			if got, want := m.approval.choiceDraft, "是这个 https://golder-cli.pages.dev"; got != want {
				t.Fatalf("choice draft = %q, want %q", got, want)
			}
			if got := m.input.Value(); got != "existing composer draft" {
				t.Fatalf("paste leaked into composer: %q", got)
			}
			if cmd == nil {
				t.Fatal("paste did not reassert keyboard protocol")
			}
			if raw, ok := cmd().(tea.RawMsg); !ok || !strings.Contains(fmt.Sprint(raw.Msg), "\x1b[=1;1u") {
				t.Fatal("paste did not restore the keyboard protocol")
			}
			select {
			case answer := <-reply:
				t.Fatalf("paste submitted without Enter: %+v", answer)
			default:
			}
			m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
			if answer := awaitChoice(t, reply); !answer.Custom || answer.Label != "是这个 https://golder-cli.pages.dev" {
				t.Fatalf("custom answer = %+v", answer)
			}
		})
	}
}

func TestChoiceCardMultilinePastePreservesAnswerAndLayout(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'o', Text: "o"})
	const text = "first\n第二行\tvalue\r\nlast"
	next, _ := m.Update(tea.PasteMsg{Content: text})
	m = next.(Model)
	if got := m.approval.choiceDraft; got != text {
		t.Fatalf("multiline paste changed answer: %q", got)
	}
	view := stripANSI(m.approvalView(100))
	if strings.Count(view, "\n") != 2 || !strings.Contains(view, "first↵第二行⇥value↵last") {
		t.Fatalf("multiline preview broke the three-row dialog: %q", view)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if answer := awaitChoice(t, reply); !answer.Custom || answer.Label != text {
		t.Fatalf("multiline answer = %+v", answer)
	}
}

func TestChoiceCardLongPasteDoesNotUseComposerPlaceholder(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'o', Text: "o"})
	text := strings.Repeat("x", pasteCollapseChars+1)
	next, _ := m.Update(tea.PasteMsg{Content: text})
	m = next.(Model)
	if m.approval.choiceDraft != text || m.input.Value() != "" || len(m.pastes) != 0 {
		t.Fatal("long choice paste was changed or stored in the composer")
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if answer := awaitChoice(t, reply); !answer.Custom || answer.Label != text {
		t.Fatalf("long answer was not delivered intact: length=%d", len(answer.Label))
	}
}

func TestChoiceCardOtherPasteKeysRequestTextClipboard(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{{Code: 'v', Mod: tea.ModCtrl}, {Code: 'v', Mod: tea.ModSuper}} {
		m := NewModel(Options{})
		m.openChoice(testChoiceRequest(), make(chan agenttool.AskUserAnswer, 1))
		m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'o', Text: "o"})
		next, cmd := m.Update(key)
		m = next.(Model)
		if cmd == nil || !m.approval.active || !m.approval.choiceTyping || m.input.Value() != "" {
			t.Fatalf("%s did not request clipboard while retaining choice focus", key.String())
		}
		if got, want := fmt.Sprintf("%T", cmd()), fmt.Sprintf("%T", tea.ReadClipboard()); got != want {
			t.Fatalf("%s command = %s, want clipboard request %s", key.String(), got, want)
		}
	}
}

func TestChoiceCardSwallowsPasteUntilOtherSelected(t *testing.T) {
	for _, msg := range []tea.Msg{tea.PasteMsg{Content: "2"}, tea.ClipboardMsg{Content: "2"}} {
		reply := make(chan agenttool.AskUserAnswer, 1)
		m := NewModel(Options{})
		m.input.SetValue("existing composer draft")
		m.openChoice(testChoiceRequest(), reply)
		next, _ := m.Update(msg)
		m = next.(Model)
		if !m.approval.active || m.approval.choiceTyping || m.input.Value() != "existing composer draft" {
			t.Fatalf("paste escaped or answered the choice: approval=%+v input=%q", m.approval, m.input.Value())
		}
		select {
		case answer := <-reply:
			t.Fatalf("paste unexpectedly selected an option: %+v", answer)
		default:
		}
	}
}

func TestApprovalModalDoesNotLeakPastedText(t *testing.T) {
	for _, msg := range []tea.Msg{tea.PasteMsg{Content: "yes"}, tea.ClipboardMsg{Content: "yes"}} {
		reply := make(chan judge.ApprovalAnswer, 1)
		m := NewModel(Options{})
		m.input.SetValue("existing composer draft")
		m.openApproval(testApprovalRequest(), reply)
		next, _ := m.Update(msg)
		m = next.(Model)
		if !m.approval.active || m.input.Value() != "existing composer draft" {
			t.Fatalf("paste escaped the approval modal: active=%t input=%q", m.approval.active, m.input.Value())
		}
		select {
		case answer := <-reply:
			t.Fatalf("paste unexpectedly answered approval: %+v", answer)
		default:
		}
	}
}

// TestChoiceCardOtherBlankEscAndResume locks the Other-input rules: blank
// Enter does not answer, Esc returns to the option list without closing the
// card, and the draft survives a trip back to the list.
func TestChoiceCardOtherBlankEscAndResume(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testChoiceRequest(), reply)

	// Enter on the highlighted Other row enters typing too (three downs from
	// the no-selection start).
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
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
	if !m.approval.active || m.approval.selected != 0 {
		t.Fatalf("digit shortcut did not select option 1: active=%t selected=%d", m.approval.active, m.approval.selected)
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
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
