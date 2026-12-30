package tui

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/ui"
)

func TestChoiceCardWrapsLongOptionsWithoutEllipsis(t *testing.T) {
	reply := make(chan agenttool.AskUserAnswer, 1)
	m := NewModel(Options{})
	m.width, m.height = 48, 24
	longLabel := "Option label with a long tail OPTION_END"
	longDescription := "description with a long tail DESCRIPTION_END"
	m.openChoice(agenttool.AskUserRequest{
		Question: "Pick an option",
		Options: []agenttool.AskUserOption{
			{Label: longLabel, Description: longDescription},
			{Label: "short"},
		},
	}, reply)
	segments := m.approval.rowSegments(0, m.approval.rows[0], m.width)
	if got, want := strings.Join(segments, ""), "○ "+longLabel+" — "+longDescription; got != want {
		t.Fatalf("wrapped option lost text: got %q want %q", got, want)
	}
	if len(segments) < 2 {
		t.Fatalf("long option did not wrap: %q", segments)
	}
	view := stripANSI(m.approvalView(m.width))
	if strings.Contains(view, ellipsis) {
		t.Fatalf("choice card truncated an option with an ellipsis:\n%s", view)
	}
	lines := strings.Split(view, "\n")
	if got, want := m.approvalRowsHeight(), len(lines); got != want {
		t.Fatalf("approvalRowsHeight = %d, rendered lines = %d:\n%s", got, want, view)
	}
	for _, line := range lines {
		if ui.Width(line) > m.width {
			t.Fatalf("wrapped choice line exceeds width %d (%d): %q", m.width, ui.Width(line), line)
		}
	}
}
