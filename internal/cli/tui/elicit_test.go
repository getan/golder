package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
)

func testElicitation() agentcore.ElicitationRequest {
	return agentcore.ElicitationRequest{
		Source:  "mcp:x",
		Tool:    "x_post",
		Message: "Approve this X post?\n\nhello",
		Mode:    "form",
	}
}

func awaitElicitation(t *testing.T, ch chan agentcore.ElicitationAnswer) agentcore.ElicitationAnswer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(2 * time.Second):
		t.Fatal("no elicitation answer delivered")
		return agentcore.ElicitationAnswer{}
	}
}

func TestElicitDialogShowsSourceAndMessageAndApproves(t *testing.T) {
	reply := make(chan agentcore.ElicitationAnswer, 1)
	m := NewModel(Options{})
	m.openElicit(testElicitation(), reply)
	view := m.approvalView(100)
	for _, want := range []string{"x_post", "mcp:x", "Approve this X post?", "Approve", "Decline", "Cancel"} {
		if !strings.Contains(view, want) {
			t.Errorf("elicit dialog missing %q:\n%s", want, view)
		}
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	ans := awaitElicitation(t, reply)
	if ans.Action != "accept" {
		t.Fatalf("action = %q, want accept", ans.Action)
	}
	if m.approval.active {
		t.Error("elicit dialog must close after an answer")
	}
}

func TestElicitDialogDeclineAndEscCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  tea.KeyPressMsg
		want string
	}{
		{"n declines", tea.KeyPressMsg{Code: 'n', Text: "n"}, "decline"},
		{"esc cancels", tea.KeyPressMsg{Code: tea.KeyEscape}, "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := make(chan agentcore.ElicitationAnswer, 1)
			m := NewModel(Options{})
			m.openElicit(testElicitation(), reply)
			m = pressChoiceKey(t, m, tc.key)
			ans := awaitElicitation(t, reply)
			if ans.Action != tc.want {
				t.Fatalf("action = %q, want %q", ans.Action, tc.want)
			}
		})
	}
}

func TestElicitDialogQueuesBehindOpenDialog(t *testing.T) {
	reply1 := make(chan agentcore.ElicitationAnswer, 1)
	reply2 := make(chan agentcore.ElicitationAnswer, 1)
	m := NewModel(Options{})
	m.running = true
	m.openElicit(testElicitation(), reply1)
	m.approvalQueue = append(m.approvalQueue, elicitRequestMsg{req: testElicitation(), reply: reply2})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if ans := awaitElicitation(t, reply1); ans.Action != "accept" {
		t.Fatalf("first answer = %+v, want accept", ans)
	}
	if !m.approval.active || m.approval.kind != "elicit" {
		t.Fatalf("queued elicitation did not open: active=%t kind=%q", m.approval.active, m.approval.kind)
	}
}

func TestFailClosedElicitCancels(t *testing.T) {
	reply := make(chan agentcore.ElicitationAnswer, 1)
	failClosedPrompt(elicitRequestMsg{reply: reply})
	if ans := awaitElicitation(t, reply); ans.Action != "cancel" {
		t.Fatalf("action = %q, want cancel", ans.Action)
	}
}
