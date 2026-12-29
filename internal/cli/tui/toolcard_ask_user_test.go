package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agenttool"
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

// TestAskUserCardRunningIsCompact: while the interactive choice card owns the
// question and options above the composer, the transcript card is only a status
// line so the prompt is not painted twice. The full list returns on completion
// (covered by the answered-card cases below).
func TestAskUserCardRunningIsCompact(t *testing.T) {
	card := askUserTestCard()
	out := stripANSI(card.render(DefaultTheme(), 80))
	if !strings.Contains(out, "Asking a question") {
		t.Errorf("running ask_user card missing headline:\n%s", out)
	}
	for _, unwanted := range []string{
		"How should I tag the Lark release?",
		"lark-v1.5.73", "marker tag only",
		"v1.6.22", "release tag and build",
		"Other", "type a different answer",
		"✓",
		"map[", "Ran ask_user", "[map[",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("running ask_user card duplicated prompt text %q:\n%s", unwanted, out)
		}
	}
}

// TestChoicePromptIsNotDuplicatedInTranscript renders the full frame while an
// ask_user call waits: the transcript owns only the status headline and the
// interactive choice card is the single place the question and options appear.
func TestChoicePromptIsNotDuplicatedInTranscript(t *testing.T) {
	m := NewModel(Options{})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	card := askUserTestCard()
	m.transcript.addToolCard(&card)
	reply := make(chan agenttool.AskUserAnswer, 1)
	m.openChoice(testChoiceRequest(), reply)
	m.relayout()

	frame := stripANSI(renderContentStr(m))
	if strings.Count(frame, "How should I tag the Lark release?") != 1 {
		t.Errorf("question should appear only in the choice card:\n%s", frame)
	}
	if strings.Count(frame, "lark-v1.5.73") != 1 || strings.Count(frame, "v1.6.22") != 1 {
		t.Errorf("options should appear only in the choice card:\n%s", frame)
	}
	if !strings.Contains(frame, "Asking a question") || !strings.Contains(frame, "Pick one option and press Enter to confirm.") {
		t.Errorf("frame lost the compact status or choice prompt:\n%s", frame)
	}
	if strings.Contains(frame, "✓") {
		t.Errorf("active choice frame shows a checkmark before confirmation:\n%s", frame)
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
	raw := card.render(DefaultTheme(), 80)
	if !strings.Contains(raw, "48;5;39") {
		t.Errorf("picked option is not drawn on the blue selection background")
	}
	var rawLine string
	for _, line := range strings.Split(raw, "\n") {
		if strings.Contains(stripANSI(line), "✓ v1.6.22") {
			rawLine = line
			break
		}
	}
	if rawLine == "" || !strings.HasPrefix(rawLine, "  \x1b[") {
		t.Fatalf("picked option highlight should be indented after two plain spaces: %q", rawLine)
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
