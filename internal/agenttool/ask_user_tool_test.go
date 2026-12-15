package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func askUserResultText(t *testing.T, res agentcore.AgentToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("content = %#v, want one text block", res.Content)
	}
	tc, ok := res.Content[0].(agentcore.TextContent)
	if !ok {
		t.Fatalf("content[0] = %T, want TextContent", res.Content[0])
	}
	return tc.Text
}

func TestAskUserToolNameSchemaAndMode(t *testing.T) {
	tool := &AskUserTool{}
	if got := tool.Name(); got != "ask_user" {
		t.Fatalf("Name() = %q, want ask_user", got)
	}
	if !json.Valid(tool.Schema()) {
		t.Fatal("Schema() is not valid JSON")
	}
	if tool.ExecutionMode() != agentcore.ToolExecutionSequential {
		t.Fatal("ask_user blocks on the user and must run sequentially")
	}
	if !strings.Contains(tool.Description(), "Other") {
		t.Fatal("the tool description must say the card adds its own Other option")
	}
}

func TestAskUserToolValidatesBeforeAsking(t *testing.T) {
	called := false
	tool := &AskUserTool{Ask: func(context.Context, AskUserRequest) (AskUserAnswer, error) {
		called = true
		return AskUserAnswer{}, nil
	}}
	cases := []struct{ name, args string }{
		{"bad json", `{`},
		{"missing question", `{"options":["A","B"]}`},
		{"blank question", `{"question":"  ","options":["A","B"]}`},
		{"one option", `{"question":"pick","options":["A"]}`},
		{"too many options", `{"question":"pick","options":["A","B","C","D","E","F","G"]}`},
		{"blank label", `{"question":"pick","options":["A"," "]}`},
		{"blank object label", `{"question":"pick","options":[{"label":"A"},{"label":" "}]}`},
		{"duplicate labels", `{"question":"pick","options":["A","A"]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := tool.Execute(context.Background(), "id", json.RawMessage(c.args), nil); err == nil {
				t.Fatalf("Execute(%s) accepted malformed arguments", c.args)
			}
		})
	}
	if called {
		t.Fatal("Ask must not be called for malformed arguments")
	}
}

func TestAskUserToolReturnsSelectedOption(t *testing.T) {
	var got AskUserRequest
	tool := &AskUserTool{Ask: func(_ context.Context, req AskUserRequest) (AskUserAnswer, error) {
		got = req
		return AskUserAnswer{Index: 1, Label: "v1.6.22"}, nil
	}}
	args := json.RawMessage(`{"question":"Which tag should I create?","options":[{"label":"lark-v1.5.73","description":"marker only"},{"label":"v1.6.22","description":"release and build"}]}`)
	res, err := tool.Execute(context.Background(), "call-1", args, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got.Question != "Which tag should I create?" || len(got.Options) != 2 {
		t.Fatalf("request = %+v", got)
	}
	if got.Options[0].Label != "lark-v1.5.73" || got.Options[0].Description != "marker only" {
		t.Fatalf("first option = %+v", got.Options[0])
	}
	text := askUserResultText(t, res)
	if !strings.Contains(text, "option 2") || !strings.Contains(text, "v1.6.22") {
		t.Fatalf("result = %q, want the picked option named", text)
	}
	details, ok := res.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %T, want a structured map", res.Details)
	}
	if details["selected"] != 1 || details["custom"] != false || details["answer"] != "v1.6.22" {
		t.Fatalf("details = %#v, want selected=1 answer=v1.6.22", details)
	}
	if details["question"] != "Which tag should I create?" {
		t.Fatalf("details question = %v", details["question"])
	}
}

func TestAskUserToolAcceptsStringOptionsAndCustomAnswer(t *testing.T) {
	tool := &AskUserTool{Ask: func(_ context.Context, req AskUserRequest) (AskUserAnswer, error) {
		if len(req.Options) != 2 || req.Options[0].Label != "A" || req.Options[1].Label != "B" {
			t.Errorf("options = %+v, want labels A and B", req.Options)
		}
		return AskUserAnswer{Index: -1, Label: "tag it differently", Custom: true}, nil
	}}
	res, err := tool.Execute(context.Background(), "id",
		json.RawMessage(`{"question":"pick","options":["A","B"]}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := askUserResultText(t, res)
	if !strings.Contains(text, "tag it differently") {
		t.Fatalf("result = %q, want the typed answer", text)
	}
	details, ok := res.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %T, want a structured map", res.Details)
	}
	if details["selected"] != -1 || details["custom"] != true || details["answer"] != "tag it differently" {
		t.Fatalf("details = %#v, want the custom answer", details)
	}
}

func TestAskUserToolWithoutUIExplainsInsteadOfBlocking(t *testing.T) {
	tool := &AskUserTool{}
	res, err := tool.Execute(context.Background(), "id",
		json.RawMessage(`{"question":"pick","options":["A","B"]}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := strings.ToLower(askUserResultText(t, res))
	if !strings.Contains(text, "no interactive user") {
		t.Fatalf("result = %q, want an explanation that no user can answer", text)
	}
}

func TestAskUserToolPropagatesAskError(t *testing.T) {
	want := errors.New("cancelled while waiting")
	tool := &AskUserTool{Ask: func(context.Context, AskUserRequest) (AskUserAnswer, error) {
		return AskUserAnswer{}, want
	}}
	_, err := tool.Execute(context.Background(), "id",
		json.RawMessage(`{"question":"pick","options":["A","B"]}`), nil)
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want the Ask error", err)
	}
}

func TestAskUserToolRejectsInvalidAnswer(t *testing.T) {
	for _, ans := range []AskUserAnswer{
		{Index: -1},
		{Index: 2, Label: "C"},
		{Index: -1, Label: "   ", Custom: true},
	} {
		tool := &AskUserTool{Ask: func(context.Context, AskUserRequest) (AskUserAnswer, error) {
			return ans, nil
		}}
		if _, err := tool.Execute(context.Background(), "id",
			json.RawMessage(`{"question":"pick","options":["A","B"]}`), nil); err == nil {
			t.Fatalf("answer %+v was accepted, want an error", ans)
		}
	}
}
