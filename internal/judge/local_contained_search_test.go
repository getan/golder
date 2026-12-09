package judge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

func TestContainedProjectSearchGate(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	makeCall := func(command string, extras map[string]any) agentcore.AgentToolCall {
		args := map[string]any{"command": command, "sandbox_permissions": "require_escalated"}
		for k, v := range extras {
			args[k] = v
		}
		raw, _ := json.Marshal(args)
		return agentcore.AgentToolCall{Name: "bash", Arguments: raw}
	}
	for _, tc := range []struct {
		name, command string
		extra         map[string]any
		local         bool
	}{
		{"relative", `rg -n 'IBIT' a.py | head -6`, nil, true},
		{"absolute cd", `cd ` + root + ` && rg -n 'IBIT' a.py | head -6; rg -n 'foo|bar' a.py | head -4`, nil, true},
		{"grep example", `cd ` + root + ` && grep -n 'load_dbn_daily_bars' strategies/us_etf_composite/app/deploy.py | head -3; grep -n '^def main' strategies/us_etf_composite/app/deploy.py`, nil, true},
		{"grep outside", `grep -n x ../secret`, nil, false},
		{"grep file option", `grep -f ../secret a.py`, nil, false},
		{"grep redirect", `grep -n x a.py > output`, nil, false},
		{"cat with head", `cd ` + root + ` && cat a.py | head -3`, nil, true},
		{"list", `ls -la .`, nil, true},
		{"count", `wc -l a.py`, nil, true},
		{"tail", `tail -5 a.py`, nil, true},
		{"unsafe sort output", `sort -o a.py a.py`, nil, false},
		{"awk shell", `awk 'BEGIN {system("touch x")}' a.py`, nil, false},
		{"find exec", `find . -exec touch x \;`, nil, false},
		{"relative cd", `cd . && rg -n x a.py`, nil, true},
		{"outside cd", `cd ` + outside + ` && rg -n x a.py`, nil, false},
		{"parent", `rg -n x ../secret`, nil, false},
		{"symlink", `rg -n x link/file`, nil, false},
		{"preprocessor", `rg --pre sh x a.py`, nil, false},
		{"redirect", `rg -n x a.py > output`, nil, false},
		{"substitution", `rg -n "$(whoami)" a.py`, nil, false},
		{"network", `rg -n x a.py`, map[string]any{"network": "on"}, false},
		{"profile", `rg -n x a.py`, map[string]any{"profile": "go"}, false},
		{"dangerous", `cd ` + root + ` && rm -rf .`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := makeCall(tc.command, tc.extra)
			if got := containedProjectSearch(call, root); got != tc.local {
				t.Fatalf("recognizer = %v, want %v", got, tc.local)
			}
			spy := &nextSpy{}
			gate := ConsentGate(ConsentOpts{Mode: permissions.New(permissions.Auto), Cwd: root,
				Classifier: Local{Next: spy}, Sandboxed: func(string) bool { return true }})
			dec := gate(context.Background(), call)
			if tc.local && (spy.called != 0 || dec == nil || !dec.Sandbox || dec.Direct || dec.Bare) {
				t.Fatalf("expected local containment; reviewer calls=%d decision=%+v", spy.called, dec)
			}
			if !tc.local && tc.extra == nil && spy.called == 0 && (dec == nil || !dec.Block) {
				t.Fatalf("unrecognized call skipped reviewer: %+v", dec)
			}
		})
	}
}

func TestContainedSearchDoesNotHideCapabilityDecisions(t *testing.T) {
	root := t.TempDir()
	raw, _ := json.Marshal(map[string]string{"command": "rg -n x a.py", "sandbox_permissions": "require_escalated"})
	call := agentcore.AgentToolCall{Name: "bash", Arguments: raw}
	denied := agentcore.ToolResultMessage{ToolName: "bash", IsError: true,
		Content: agentcore.ContentList{agentcore.NewTextContent("sandbox-exec: operation not permitted")}}
	for _, tc := range []struct {
		name      string
		mode      permissions.Mode
		sandboxed bool
		prior     bool
	}{
		{"ask", permissions.Ask, true, false},
		{"no sandbox", permissions.Auto, false, false},
		{"previous denial", permissions.Auto, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &nextSpy{}
			gate := ConsentGate(ConsentOpts{Mode: permissions.New(tc.mode), Cwd: root,
				Classifier: Local{Next: spy}, Sandboxed: func(string) bool { return tc.sandboxed }})
			ctx := context.Background()
			if tc.prior {
				ctx = agentcore.WithMessageSnapshot(ctx, agentcore.MessageList{denied})
			}
			_ = gate(ctx, call)
			if spy.called != 1 {
				t.Fatalf("reviewer called %d times, want 1", spy.called)
			}
		})
	}
}
