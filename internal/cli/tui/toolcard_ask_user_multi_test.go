package tui

import (
	"strings"
	"testing"
)

func TestAskUserCardShowsMultipleSelections(t *testing.T) {
	card := askUserTestCard()
	details := askUserDetails(0, false, "lark-v1.5.73, v1.6.22")
	details["selectedOptions"] = []int{0, 1}
	details["multiSelect"] = true
	card.complete(true, "The user chose options 1, 2: lark-v1.5.73, v1.6.22", details)

	out := stripANSI(card.render(DefaultTheme(), 80))
	for _, want := range []string{"✓ lark-v1.5.73", "✓ v1.6.22", "○ Other"} {
		if !strings.Contains(out, want) {
			t.Errorf("multi card missing %q:\n%s", want, out)
		}
	}
	raw := card.render(DefaultTheme(), 80)
	if got := strings.Count(raw, "48;5;39"); got < 2 {
		t.Fatalf("selected rows with background = %d, want at least 2:\n%s", got, raw)
	}
}
