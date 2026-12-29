package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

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
	if view := m.approvalView(80); strings.Contains(view, "48;5;39") {
		t.Fatal("choice card pre-highlighted a row before the user selected one")
	}
	m = pressChoiceKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	view := m.approvalView(80)
	if !strings.Contains(view, "48;5;39") {
		t.Fatalf("choice card selection has no blue background:\n%q", view)
	}
	var selectedLine string
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(stripANSI(line), "› ○ lark-v1.5.73") {
			selectedLine = line
			break
		}
	}
	if selectedLine == "" {
		t.Fatalf("selected choice row missing:\n%s", stripANSI(view))
	}
	if !strings.HasPrefix(selectedLine, "› ") {
		t.Fatalf("selection highlight covers the cursor: %q", selectedLine)
	}
	want := "› " + renderSelectedText(m.theme, "○ lark-v1.5.73 — marker tag only") + m.theme.System.Render("  (1)")
	if selectedLine != want {
		t.Fatalf("selected row = %q, want highlight only over option content %q", selectedLine, want)
	}
	if strings.HasSuffix(selectedLine, " ") {
		t.Fatalf("selected row is padded to the full width: %q", selectedLine)
	}
}

func TestRenderSelectedWrappedKeepsIndentUnstyled(t *testing.T) {
	theme := DefaultTheme()
	raw := renderSelectedWrapped(theme, "  ✓ first\n    second line", "  ", bodyIndent)
	if !strings.HasPrefix(raw, "  \x1b[") {
		t.Fatalf("first-line indent is inside the highlight: %q", raw)
	}
	if !strings.Contains(raw, "\n    \x1b[") {
		t.Fatalf("continuation indent is inside the highlight: %q", raw)
	}
	if got := stripANSI(raw); got != "  ✓ first\n    second line" {
		t.Fatalf("stripped wrapped row = %q", got)
	}
}
