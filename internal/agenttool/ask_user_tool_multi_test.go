package agenttool

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestAskUserToolMultiSelect(t *testing.T) {
	tool := &AskUserTool{Ask: func(_ context.Context, req AskUserRequest) (AskUserAnswer, error) {
		if !req.MultiSelect {
			t.Fatal("multiSelect was not passed to the card")
		}
		return AskUserAnswer{Indexes: []int{2, 0}}, nil
	}}
	res, err := tool.Execute(context.Background(), "id", json.RawMessage(
		`{"question":"pick","multiSelect":true,"options":["A","B","C"]}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := askUserResultText(t, res)
	if !strings.Contains(text, "options 1, 3") || !strings.Contains(text, "A, C") {
		t.Fatalf("result = %q, want the sorted multi-selection", text)
	}
	details, ok := res.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %T, want a structured map", res.Details)
	}
	if got := details["selectedOptions"]; !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("selectedOptions = %#v, want [0 2]", got)
	}
	if details["multiSelect"] != true || details["selected"] != 0 {
		t.Fatalf("details = %#v, want multiSelect and first selected index", details)
	}
}

func TestAskUserToolMultiSelectRequiresAnOption(t *testing.T) {
	tool := &AskUserTool{Ask: func(context.Context, AskUserRequest) (AskUserAnswer, error) {
		return AskUserAnswer{}, nil
	}}
	if _, err := tool.Execute(context.Background(), "id", json.RawMessage(
		`{"question":"pick","multiSelect":true,"options":["A","B"]}`), nil); err == nil {
		t.Fatal("an empty multi-selection was accepted")
	}
}

func TestAskUserToolSchemaAdvertisesMultiSelect(t *testing.T) {
	tool := &AskUserTool{}
	if !strings.Contains(string(tool.Schema()), `"multiSelect"`) {
		t.Fatal("schema does not advertise multiSelect")
	}
}
