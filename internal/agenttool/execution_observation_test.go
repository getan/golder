package agenttool

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/seatbelt"
)

type observationRunner struct{ command string }

func (r observationRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	return []string{shell, flag, r.command}, func() {}, nil
}

func (r observationRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	return []string{argv[0], argv[1], r.command}, func() {}, nil
}

func TestZeroExitPermissionTextIsOnlyAnObservation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	root := t.TempDir()
	runner := observationRunner{command: `printf 'bash: /bin/ps: Operation not permitted\nsecret=example-private-value\n' >&2; exit 0`}
	result, err := runBash(t, &BashTool{Dir: root, Sandbox: runner}, map[string]any{"command": "ps | awk '{print}'"}, nil)
	if err != nil || result.IsError {
		t.Fatalf("successful pipeline semantics changed: result=%+v err=%v", result, err)
	}
	details := resultDetails(t, result)
	obs, ok := execobserve.FromDetails(details)
	if !ok || obs.Cwd != root || obs.Envelope != "sandbox" || obs.ExitCode != 0 || obs.Diagnostic != "operation_not_permitted" || details["sandboxDenied"] != nil {
		t.Fatalf("observation=%+v ok=%t details=%+v", obs, ok, details)
	}
	raw, err := json.Marshal(details[execobserve.DetailKey])
	if err != nil || strings.Contains(string(raw), "example-private-value") || strings.Contains(string(raw), "/bin/ps") {
		t.Fatalf("metadata leaked process output: %s %v", raw, err)
	}
}

func TestBackgroundObservationUsesRetainedOutputAndLaunchIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	root := t.TempDir()
	runner := observationRunner{command: `printf 'permission denied\n'; sleep 0.4; exit 0`}
	bash := &BashTool{Dir: root, Sandbox: runner, Sessions: sessions}
	started, err := runBashCtx(t, context.Background(), bash, map[string]any{"command": "fixture", "yield_time_ms": 250}, nil)
	if err != nil {
		t.Fatal(err)
	}
	initial := resultDetails(t, started)
	if initial["status"] != "running" {
		t.Fatalf("fixture unexpectedly completed before yielding: %+v", initial)
	}
	finished := runToolArgs(t, &WriteStdinTool{Sessions: sessions}, map[string]any{"bash_id": initial["bash_id"], "yield_time_ms": 2000})
	details := resultDetails(t, finished)
	obs, ok := execobserve.FromDetails(details)
	if !ok || finished.IsError || obs.ExecutionID != initial["execution_id"] || obs.Cwd != root || obs.ExitCode != 0 || obs.Diagnostic != "permission_denied" {
		t.Fatalf("background observation=%+v ok=%t details=%+v", obs, ok, details)
	}
}
