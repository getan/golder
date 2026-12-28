package agenttool

// The todo tool's description sits next to the tool schema the model reads at
// decision time, so it has to state the opening rule itself: a distant system
// prompt paragraph can be outweighed by an earlier instruction, which is how the
// "todo is still not the first tool call" report happened.

import (
	"strings"
	"testing"
)

func TestTodoDescriptionPinsFirstCall(t *testing.T) {
	desc := (&TodoTool{}).Description()
	for _, want := range []string{
		"FIRST tool call",
		"same message as the one- or two-sentence plan",
		"A simple one-shot lookup or single-step action does not need todo",
		"If no tools are needed, answer directly without calling todo",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("todo description is missing %q: %s", want, desc)
		}
	}
	// The contract that makes the tool workable must survive the rewrite.
	for _, want := range []string{"ENTIRE list every call", "it replaces", "in_progress"} {
		if !strings.Contains(desc, want) {
			t.Errorf("todo description lost a contract detail %q: %s", want, desc)
		}
	}
}
