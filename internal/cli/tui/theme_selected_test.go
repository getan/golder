package tui

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/agenttool"
)

func TestRenderSelectedTextPaintsOnlyTheText(t *testing.T) {
	out := renderSelectedText(DefaultTheme(), "› option")
	if !strings.Contains(out, "48;5;39") {
		t.Fatalf("selected row has no blue background: %q", out)
	}
	if got := stripANSI(out); got != "› option" {
		t.Fatalf("selected row = %q, want only the text (no padding)", got)
	}
}

func TestChoiceCardSelectionUsesBlueBackground(t *testing.T) {
	m := NewModel(Options{})
	reply := make(chan agenttool.AskUserAnswer, 1)
	m.openChoice(testChoiceRequest(), reply)
	view := m.approvalView(80)
	if !strings.Contains(view, "48;5;39") {
		t.Fatalf("choice card selection has no blue background:\n%q", view)
	}
	var selectedLine string
	for _, line := range strings.Split(stripANSI(view), "\n") {
		if strings.Contains(line, "› lark-v1.5.73") {
			selectedLine = line
			break
		}
	}
	if selectedLine == "" {
		t.Fatalf("selected choice row missing:\n%s", stripANSI(view))
	}
	if strings.HasSuffix(selectedLine, " ") {
		t.Fatalf("selected row is padded to the full width: %q", selectedLine)
	}
}
