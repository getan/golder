package provider

import (
	"strings"
	"testing"
)

func TestSystemPromptForCommandCode(t *testing.T) {
	const base = "base prompt"
	got := SystemPromptFor("commandcode", base)
	if !strings.HasPrefix(got, base+"\n\n") || !strings.Contains(got, "Command Code execution rule:") {
		t.Fatalf("commandcode prompt = %q", got)
	}
	if again := SystemPromptFor("commandcode", got); again != got {
		t.Fatalf("rule was duplicated: %q", again)
	}
	if got := SystemPromptFor("command-code", base); !strings.Contains(got, "Command Code execution rule:") {
		t.Fatalf("alias prompt = %q", got)
	}
	if got := SystemPromptFor("commandcode", ""); got != commandCodeExecutionPrompt {
		t.Fatalf("empty prompt = %q", got)
	}
	for _, name := range []string{"opencode-go", "deepseek", "", "commandcode-other"} {
		if got := SystemPromptFor(name, base); got != base {
			t.Fatalf("%q prompt = %q, want unchanged", name, got)
		}
	}
}
