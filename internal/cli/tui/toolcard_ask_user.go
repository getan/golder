package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The ask_user card.
//
// ask_user is a question with a small set of options, not a command whose
// arguments are the interesting part. The generic tool card would print the
// decoded call arguments as `map[...]`, which is both noisy and unreadable.
// While the call is waiting, the interactive choice card above the composer is
// the single place that owns the question and options; the transcript card
// stays a compact "Asking a question" headline. Once the call completes, this
// card shows the question and the same option list the user saw, with the
// picked row marked and an Other row for a typed answer. The result text still
// goes to the model; the structured Details are what this renderer reads.

type askUserCardOption struct {
	label       string
	description string
}

type askUserCardData struct {
	question string
	options  []askUserCardOption
	selected []int
	answered bool
	custom   bool
	answer   string
}

const askUserOtherLabel = "Other"

func (c toolCard) isAskUser() bool {
	return strings.EqualFold(strings.TrimSpace(c.name), "ask_user")
}

// parseAskUserCard reads the question and options from the call input, then
// overlays the answer from the result Details. Sessions written before the
// Details existed still have the result sentence, so that is the fallback.
func parseAskUserCard(input map[string]any, result string, details any) *askUserCardData {
	data := &askUserCardData{}
	if input != nil {
		data.question = argString(input["question"])
		data.options = askUserOptionsFromAny(input["options"])
	}
	if m, ok := details.(map[string]any); ok {
		if q := argString(m["question"]); q != "" {
			data.question = q
		}
		if opts := askUserOptionsFromAny(m["options"]); len(opts) > 0 {
			data.options = opts
		}
		if selected := askUserIntsFromAny(m["selectedOptions"]); len(selected) > 0 {
			data.selected = selected
			data.answered = true
		} else if selected, ok := askUserInt(m["selected"]); ok && selected >= 0 {
			data.selected = []int{selected}
			data.answered = true
		}
		if custom, _ := m["custom"].(bool); custom {
			data.custom = true
			data.selected = nil
			data.answered = true
		}
		if answer := argString(m["answer"]); answer != "" {
			data.answer = answer
			data.answered = true
		}
	}
	if !data.answered {
		parseAskUserResult(data, result)
	}
	if len(data.selected) > 0 && data.answer == "" {
		labels := make([]string, 0, len(data.selected))
		for _, i := range data.selected {
			if i >= 0 && i < len(data.options) {
				labels = append(labels, data.options[i].label)
			}
		}
		data.answer = strings.Join(labels, ", ")
	}
	if len(data.selected) == 0 && data.answer != "" && !data.custom {
		for i, opt := range data.options {
			if opt.label == data.answer {
				data.selected = []int{i}
				break
			}
		}
	}
	return data
}

// parseAskUserResult fills the answer from the older text-only result form.
// The Details path above is preferred; this keeps replayed sessions readable.
func parseAskUserResult(data *askUserCardData, result string) {
	text := strings.TrimSpace(result)
	if text == "" {
		return
	}
	if m := askUserChosenRE.FindStringSubmatch(text); m != nil {
		var n int
		if _, err := fmt.Sscanf(m[1], "%d", &n); err == nil && n > 0 {
			data.selected = []int{n - 1}
			data.answered = true
			data.answer = strings.TrimSpace(m[2])
		}
		return
	}
	if m := askUserCustomRE.FindStringSubmatch(text); m != nil {
		data.custom = true
		data.selected = nil
		data.answered = true
		data.answer = strings.TrimSpace(m[1])
	}
}

var (
	askUserChosenRE = regexp.MustCompile(`^The user chose option (\d+): (.*)$`)
	askUserCustomRE = regexp.MustCompile(`^The user typed a different answer: (.*)$`)
)

func askUserOptionsFromAny(v any) []askUserCardOption {
	switch list := v.(type) {
	case []any:
		out := make([]askUserCardOption, 0, len(list))
		for _, item := range list {
			if opt, ok := askUserOptionFromAny(item); ok {
				out = append(out, opt)
			}
		}
		return out
	case []map[string]any:
		out := make([]askUserCardOption, 0, len(list))
		for _, item := range list {
			if opt, ok := askUserOptionFromAny(item); ok {
				out = append(out, opt)
			}
		}
		return out
	case []askUserCardOption:
		return append([]askUserCardOption(nil), list...)
	}
	return nil
}

func askUserOptionFromAny(v any) (askUserCardOption, bool) {
	switch opt := v.(type) {
	case string:
		label := strings.TrimSpace(opt)
		return askUserCardOption{label: label}, label != ""
	case map[string]any:
		label := argString(opt["label"])
		if label == "" {
			return askUserCardOption{}, false
		}
		return askUserCardOption{label: label, description: argString(opt["description"])}, true
	}
	return askUserCardOption{}, false
}

func askUserInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

func askUserIntsFromAny(v any) []int {
	switch list := v.(type) {
	case []int:
		return append([]int(nil), list...)
	case []any:
		out := make([]int, 0, len(list))
		for _, item := range list {
			if n, ok := askUserInt(item); ok {
				out = append(out, n)
			}
		}
		return out
	case int:
		return []int{list}
	case int64:
		return []int{int(list)}
	case float64:
		return []int{int(list)}
	}
	return nil
}

// renderAskUserHeadline names the card by what happened, not by repeating the
// tool name and the decoded arguments.
func (c toolCard) renderAskUserHeadline(theme Theme) string {
	verb := "Asked a question"
	if c.state == cardRunning {
		verb = "Asking a question"
	}
	return c.statusBullet(theme) + " " + theme.ToolVerb.Render(verb)
}

// renderAskUser draws a completed ask_user card: the question and every offered
// option. The selected row is marked with a check and colored; the Other row is
// always present because it was always a valid answer, even when the user
// picked a listed option. Running cards stay a one-line headline and defer this
// list to the interactive choice card above the composer.
func (c toolCard) renderAskUser(theme Theme, width int) string {
	data := askUserCardData{}
	if c.askUser != nil {
		data = *c.askUser
	} else {
		data = *parseAskUserCard(c.input, "", nil)
	}
	if data.question == "" && len(data.options) == 0 && !data.answered {
		return ""
	}
	inner := max(1, width-2)
	var b strings.Builder
	if data.question != "" {
		b.WriteString("\n" + theme.ToolCmd.Render(wrapBodyLine("  ? ", data.question, inner)))
	}
	for i, opt := range data.options {
		selected := data.answered && !data.custom && askUserSelected(data.selected, i)
		marker := "○"
		if selected {
			marker = "✓"
		}
		text := opt.label
		if opt.description != "" {
			text += " — " + opt.description
		}
		line := wrapBodyLine("  "+marker+" ", text, inner)
		if selected {
			b.WriteString("\n" + renderSelectedWrapped(theme, line, "  ", bodyIndent))
		} else {
			b.WriteString("\n" + theme.System.Render(line))
		}
	}
	// The card always had an Other row; show it in the same list. When the
	// typed answer is the pick, fold its text into that row instead of adding
	// a second, unexplained line.
	switch {
	case data.custom:
		b.WriteString("\n" + renderSelectedWrapped(theme, wrapBodyLine("  ✓ ", "Other: "+data.answer, inner), "  ", bodyIndent))
	case askUserHasOther(data.options):
		// The model listed its own Other option; do not duplicate it.
	case data.answered && len(data.selected) > 0:
		b.WriteString("\n" + theme.System.Render(wrapBodyLine("  ○ ", "Other — type a different answer", inner)))
	case data.answered:
		// Nothing selected and no custom text: leave the unanswered state
		// visible instead of implying a pick.
		b.WriteString("\n" + theme.System.Render(wrapBodyLine("  ", "No selection was made.", inner)))
	case c.state != cardRunning:
		// The card finished without an answer (the run was interrupted or the
		// choice was released). Say so; do not keep offering a pick after the
		// question has closed.
		b.WriteString("\n" + theme.System.Render(wrapBodyLine("  ", "No selection was made.", inner)))
	default:
		b.WriteString("\n" + theme.System.Render(wrapBodyLine("  ○ ", "Other — type a different answer", inner)))
	}
	return b.String()
}

func askUserSelected(selected []int, i int) bool {
	for _, n := range selected {
		if n == i {
			return true
		}
	}
	return false
}

func askUserHasOther(options []askUserCardOption) bool {
	for _, opt := range options {
		if strings.EqualFold(strings.TrimSpace(opt.label), askUserOtherLabel) {
			return true
		}
	}
	return false
}
