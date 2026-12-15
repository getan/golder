package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agenttool"
)

func testMultiChoiceRequest() agenttool.AskUserRequest {
	req := testChoiceRequest()
	req.MultiSelect = true
	return req
}

func TestChoiceCardMultiSelectTogglesAndSubmits(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testMultiChoiceRequest(), reply)

	if view := stripANSI(m.approvalView(80)); !strings.Contains(view, "[ ] lark-v1.5.73") {
		t.Fatalf("multi card missing an unchecked row:\n%s", view)
	}
	// Enter with nothing checked is not an answer.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.active {
		t.Fatal("an empty multi-selection closed the card")
	}
	select {
	case ans := <-reply:
		t.Fatalf("empty multi-selection was sent: %+v", ans)
	default:
	}

	// Space checks the highlighted row; Down + its number checks the second.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: ' ', Text: " "})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	if !m.approval.choiceChecked[0] || !m.approval.choiceChecked[1] {
		t.Fatalf("checked = %#v, want both options", m.approval.choiceChecked)
	}
	view := stripANSI(m.approvalView(80))
	for _, want := range []string{"[x] lark-v1.5.73", "[x] v1.6.22"} {
		if !strings.Contains(view, want) {
			t.Errorf("multi card missing %q:\n%s", want, view)
		}
	}
	if got := strings.Count(m.approvalView(80), "48;5;39"); got < 2 {
		t.Errorf("multi card selection backgrounds = %d, want the checked rows too:\n%s", got, m.approvalView(80))
	}

	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	ans := awaitChoice(t, reply)
	if len(ans.Indexes) != 2 || ans.Indexes[0] != 0 || ans.Indexes[1] != 1 {
		t.Fatalf("multi answer = %+v, want indexes [0 1]", ans)
	}
	if m.approval.active {
		t.Fatal("the multi card stayed open after Enter")
	}
}

func TestChoiceCardMultiSelectSpaceTogglesOnlyOptions(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.openChoice(testMultiChoiceRequest(), reply)
	// Move to Other; Space must not turn Other into a checkbox.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: ' ', Text: " "})
	if len(m.approval.choiceChecked) != 0 {
		t.Fatalf("Space on Other changed checkboxes: %#v", m.approval.choiceChecked)
	}
	// Enter on Other opens the text input, it does not submit an empty set.
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.approval.choiceTyping {
		t.Fatal("Enter on Other did not open the text input")
	}
}
