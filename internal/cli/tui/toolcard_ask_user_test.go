package tui

import (
	"strings"
	"testing"
)

func askUserTestCard() toolCard {
	return toolCard{
		id:   "ask-1",
		name: "ask_user",
		input: map[string]any{
			"question": "How should I tag the Lark release?",
			"options": []any{
				map[string]any{"label": "lark-v1.5.73", "description": "marker tag only"},
				map[string]any{"label": "v1.6.22", "description": "release tag and build"},
			},
		},
		state: cardRunning,
	}
}

func askUserDetails(selected int, custom bool, answer string) map[string]any {
	return map[string]any{
		"question": "How should I tag the Lark release?",
		"options": []map[string]any{
			{"label": "lark-v1.5.73", "description": "marker tag only"},
			{"label": "v1.6.22", "description": "release tag and build"},
		},
		"selected": selected,
		"custom":   custom,
		"answer":   answer,
	}
}

// TestAskUserCardRendersQuestionAndOptions: before an answer the card already
// shows the question and the same option list the modal showed, not the raw
// decoded arguments.
func TestAskUserCardRendersQuestionAndOptions(t *testing.T) {
	card := askUserTestCard()
	out := stripANSI(card.render(DefaultTheme(), 80))
	for _, want := range []string{
		"Asking a question",
		"How should I tag the Lark release?",
		"lark-v1.5.73", "marker tag only",
		"v1.6.22", "release tag and build",
		"Other", "type a different answer",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("running ask_user card missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"map[", "Ran ask_user", "[map["} {
		if strings.Contains(out, unwanted) {
			t.Errorf("ask_user card leaked raw arguments %q:\n%s", unwanted, out)
		}
	}
}

// TestAskUserCardMarksSelectedOption: after an answer the list stays visible
// and the picked row carries the check mark.
func TestAskUserCardMarksSelectedOption(t *testing.T) {
	card := askUserTestCard()
	card.complete(true, "The user chose option 2: v1.6.22", askUserDetails(1, false, "v1.6.22"))
	out := stripANSI(card.render(DefaultTheme(), 80))

	if !strings.Contains(out, "Asked a question") || !strings.Contains(out, "How should I tag the Lark release?") {
		t.Fatalf("finished card lost its question:\n%s", out)
	}
	if !strings.Contains(out, "✓ v1.6.22") {
		t.Errorf("picked option is not marked:\n%s", out)
	}
	if strings.Contains(out, "✓ lark-v1.5.73") {
		t.Errorf("an unselected option was marked:\n%s", out)
	}
	// The Other escape hatch stays visible, unselected.
	if !strings.Contains(out, "○ Other — type a different answer") {
		t.Errorf("Other row missing after a listed pick:\n%s", out)
	}
	if strings.Contains(out, "map[") {
		t.Errorf("finished card leaked raw arguments:\n%s", out)
	}
	if raw := card.render(DefaultTheme(), 80); !strings.Contains(raw, "48;5;39") {
		t.Errorf("picked option is not drawn on the blue selection background")
	}
}

// TestAskUserCardShowsCustomAnswer: choosing Other and typing text keeps the
// list and shows the typed answer as the selected Other row.
func TestAskUserCardShowsCustomAnswer(t *testing.T) {
	card := askUserTestCard()
	card.complete(true, "The user typed a different answer: lark-v1.5.74",
		askUserDetails(-1, true, "lark-v1.5.74"))
	out := stripANSI(card.render(DefaultTheme(), 80))
	for _, want := range []string{"Asked a question", "lark-v1.5.73", "v1.6.22", "✓ Other: lark-v1.5.74"} {
		if !strings.Contains(out, want) {
			t.Errorf("custom-answer card missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✓ lark-v1.5.73") || strings.Contains(out, "✓ v1.6.22") {
		t.Errorf("a listed option was marked for a custom answer:\n%s", out)
	}
}

// TestAskUserCardReplaysOlderResult: sessions recorded before Details existed
// only have the result sentence; the replay must still mark the choice.
func TestAskUserCardReplaysOlderResult(t *testing.T) {
	card := askUserTestCard()
	card.complete(true, "The user chose option 1: lark-v1.5.73", nil)
	out := stripANSI(card.render(DefaultTheme(), 80))
	if !strings.Contains(out, "✓ lark-v1.5.73") {
		t.Fatalf("legacy result did not mark the picked option:\n%s", out)
	}
}

func TestAskUserCardUnansweredDoesNotInventAPick(t *testing.T) {
	card := askUserTestCard()
	card.complete(false, "the choice was not answered", nil)
	out := stripANSI(card.render(DefaultTheme(), 80))
	if strings.Contains(out, "✓") {
		t.Fatalf("unanswered card marked an option:\n%s", out)
	}
	if !strings.Contains(out, "No selection was made.") {
		t.Fatalf("unanswered card did not state the outcome:\n%s", out)
	}
}
