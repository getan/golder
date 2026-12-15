// This file implements the ask_user tool: a mandatory choice card the model
// puts to the user mid-run.
//
// Stopping the turn to ask a plain-text question leaves the work unfinished
// until the user types another prompt, and the todo gate has to tell the model
// to stop at a decision. When a step forks on a choice only the user can make
// — which of two tags to cut, which of two designs to take — the model calls
// ask_user instead: the call blocks while the driver shows a choice card, and
// the picked option comes back as the tool result so the run continues from
// there with the answer.
//
// The card is the interactive driver's to draw. The TUI wires Ask to its modal
// dialog through run.Gates (see internal/cli/run/gates.go and
// internal/cli/tui/choice.go). A run with no interactive user — headless, a
// sub-agent — leaves Ask nil and the tool tells the model so instead of
// blocking forever.

package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/getan/golder/internal/agentcore"
)

// AskUserOption is one selectable choice on the card.
type AskUserOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskUserRequest is what the model asks: a question and the options to pick
// from.
type AskUserRequest struct {
	Question string
	Options  []AskUserOption
	// MultiSelect allows more than one option to be picked. The answer still
	// returns one AskUserAnswer, with Indexes listing every picked option.
	MultiSelect bool
}

// AskUserAnswer is the option the user picked, or the text they typed when
// none of the options fit.
type AskUserAnswer struct {
	// Index is the picked option's zero-based position, or -1 when the user
	// typed a custom answer (Custom is true) or did not answer at all.
	Index int
	// Indexes holds every picked option for a multi-select question. It is
	// empty for a single-select answer and for a custom answer.
	Indexes []int
	Label   string
	// Custom is set when the user chose the card's Other row and typed an
	// answer that is not among the offered options; Label is that text.
	Custom bool
}

// AskUserTool puts a choice to the user and blocks the call until they pick.
type AskUserTool struct {
	// Ask shows the choice card and waits for the pick. Nil means this run has
	// no interactive user to answer; Execute explains that to the model
	// instead of blocking.
	Ask func(ctx context.Context, req AskUserRequest) (AskUserAnswer, error)
}

const (
	askUserMinOptions = 2
	askUserMaxOptions = 6
)

// Name implements AgentTool.
func (t *AskUserTool) Name() string { return "ask_user" }

// Description implements AgentTool.
func (t *AskUserTool) Description() string {
	return "Ask the user to pick one option on a mandatory choice card and wait for the selection. " +
		"The call blocks until the user picks one; the picked option returns as the tool result so " +
		"the run continues from there instead of stopping. Use it when a step needs a decision only " +
		"the user can make and there are concrete options to choose between (2 to 6). The card " +
		"always adds its own \"Other\" option where the user can type a different answer, so do not " +
		"include an \"Other\" option yourself. Do not use it for capability approvals, which have " +
		"their own dialog, or for a question you can answer by inspecting the project."
}

// Schema implements AgentTool.
func (t *AskUserTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"question":{"type":"string","description":"The decision to put to the user, in one clear sentence."},"options":{"type":"array","description":"2 to 6 concrete options; the user must pick one, or more when multiSelect is true.","minItems":2,"maxItems":6,"items":{"type":"object","properties":{"label":{"type":"string","description":"Short option label shown on the card."},"description":{"type":"string","description":"Optional one-line detail shown beside the label."}},"required":["label"],"additionalProperties":false}},"multiSelect":{"type":"boolean","description":"Allow more than one option to be selected. The user toggles options with Space or their number and confirms the set with Enter."}},"required":["question","options"],"additionalProperties":false}`)
}

// ExecutionMode implements AgentTool. The call blocks on the user, so it runs
// sequentially: parallel siblings would open a second card behind the first.
func (t *AskUserTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

type askUserArgs struct {
	Question    string            `json:"question"`
	Options     []json.RawMessage `json:"options"`
	MultiSelect bool              `json:"multiSelect"`
}

// parseAskUserArgs validates the call before anything is shown, so a malformed
// card is a plain tool error the model can fix in its next call.
func parseAskUserArgs(raw json.RawMessage) (AskUserRequest, error) {
	var args askUserArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return AskUserRequest{}, fmt.Errorf("invalid arguments: %w", err)
	}
	req := AskUserRequest{Question: strings.TrimSpace(args.Question), MultiSelect: args.MultiSelect}
	if req.Question == "" {
		return AskUserRequest{}, errors.New("question is required")
	}
	if len(args.Options) < askUserMinOptions || len(args.Options) > askUserMaxOptions {
		return AskUserRequest{}, fmt.Errorf("options must have between %d and %d entries, got %d",
			askUserMinOptions, askUserMaxOptions, len(args.Options))
	}
	seen := make(map[string]bool, len(args.Options))
	for i, rawOpt := range args.Options {
		opt, err := parseAskUserOption(rawOpt)
		if err != nil {
			return AskUserRequest{}, fmt.Errorf("options[%d]: %w", i, err)
		}
		if seen[opt.Label] {
			return AskUserRequest{}, fmt.Errorf("options[%d]: duplicate label %q", i, opt.Label)
		}
		seen[opt.Label] = true
		req.Options = append(req.Options, opt)
	}
	return req, nil
}

// parseAskUserOption accepts the schema's object form and a bare label string:
// models routinely send a plain string list for a choice, and rejecting that
// would cost a round trip for nothing.
func parseAskUserOption(raw json.RawMessage) (AskUserOption, error) {
	var label string
	if err := json.Unmarshal(raw, &label); err == nil {
		label = strings.TrimSpace(label)
		if label == "" {
			return AskUserOption{}, errors.New("label is required")
		}
		return AskUserOption{Label: label}, nil
	}
	var opt AskUserOption
	if err := json.Unmarshal(raw, &opt); err != nil {
		return AskUserOption{}, errors.New("must be an option object or a label string")
	}
	opt.Label = strings.TrimSpace(opt.Label)
	opt.Description = strings.TrimSpace(opt.Description)
	if opt.Label == "" {
		return AskUserOption{}, errors.New("label is required")
	}
	return opt, nil
}

// Execute implements AgentTool.
func (t *AskUserTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	req, err := parseAskUserArgs(args)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if t.Ask == nil {
		return askUserResult("No interactive user is available to answer a choice in this run. Ask the user in plain text instead."), nil
	}
	ans, err := t.Ask(ctx, req)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if ans.Custom {
		text := strings.TrimSpace(ans.Label)
		if text == "" {
			return agentcore.AgentToolResult{}, errors.New("the custom answer was empty")
		}
		return askUserResultWithDetails("The user typed a different answer: "+text, req, ans, text), nil
	}
	if req.MultiSelect {
		indexes := ans.Indexes
		if len(indexes) == 0 {
			return agentcore.AgentToolResult{}, errors.New("no options were selected")
		}
		seen := make(map[int]bool, len(indexes))
		for _, i := range indexes {
			if i < 0 || i >= len(req.Options) {
				return agentcore.AgentToolResult{}, fmt.Errorf("selected option %d is out of range", i)
			}
			if seen[i] {
				return agentcore.AgentToolResult{}, fmt.Errorf("selected option %d twice", i)
			}
			seen[i] = true
		}
		sort.Ints(indexes)
		labels := make([]string, len(indexes))
		numbers := make([]string, len(indexes))
		for i, idx := range indexes {
			labels[i] = req.Options[idx].Label
			numbers[i] = strconv.Itoa(idx + 1)
		}
		text := fmt.Sprintf("The user chose options %s: %s",
			strings.Join(numbers, ", "), strings.Join(labels, ", "))
		if len(indexes) == 1 {
			text = fmt.Sprintf("The user chose option %d: %s", indexes[0]+1, labels[0])
		}
		ans.Index, ans.Indexes = indexes[0], indexes
		return askUserResultWithDetails(text, req, ans, strings.Join(labels, ", ")), nil
	}
	if ans.Index < 0 || ans.Index >= len(req.Options) {
		return agentcore.AgentToolResult{}, errors.New("the choice was not answered with a valid option")
	}
	// Name the option from the request, not from whatever the driver echoed:
	// the label the user saw is the one this call was built from.
	return askUserResultWithDetails(
		fmt.Sprintf("The user chose option %d: %s", ans.Index+1, req.Options[ans.Index].Label),
		req, ans, req.Options[ans.Index].Label), nil
}

func askUserResult(text string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// askUserResultWithDetails is an answered choice: the text is for the model,
// and the details let the transcript render the question and the option list
// structurally instead of echoing the raw call arguments.
func askUserResultWithDetails(text string, req AskUserRequest, ans AskUserAnswer, answer string) agentcore.AgentToolResult {
	options := make([]map[string]any, len(req.Options))
	for i, opt := range req.Options {
		options[i] = map[string]any{"label": opt.Label, "description": opt.Description}
	}
	selected := ans.Indexes
	if len(selected) == 0 && ans.Index >= 0 {
		selected = []int{ans.Index}
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(text)},
		Details: map[string]any{
			"kind":            "ask_user",
			"question":        req.Question,
			"options":         options,
			"selected":        ans.Index,
			"selectedOptions": selected,
			"multiSelect":     req.MultiSelect,
			"custom":          ans.Custom,
			"answer":          answer,
		},
	}
}
