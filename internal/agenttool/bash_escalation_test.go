package agenttool

// Tests for the sandbox escalation path (codex parity): a command carrying
// sandbox_permissions=require_escalated skips the sandbox wrapper, and a
// sandboxed failure that looks like a policy denial is labelled with the
// escalation hint so the model knows how to retry.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/toolchain"
)

// TestBashEscapeNoteTellsTheModelTheEnvelope locks the line that closes the
// loop between the gate and the model: the result text — all the model ever
// sees — must say which envelope the call actually ran in. The person already
// sees it on the card and in the gate's note; before this, a request that was
// re-contained looked exactly like a granted escape to the model.
func TestBashEscapeNoteTellsTheModelTheEnvelope(t *testing.T) {
	dir := t.TempDir()
	args := map[string]any{
		"command":             "echo hi",
		"sandbox_permissions": "require_escalated",
		"justification":       "needs a path outside the workspace",
	}

	// The gate contained the call: the escape was not granted, and the result
	// says so instead of letting the model assume it is outside the sandbox.
	runner := &stubRunner{}
	tool := &BashTool{Dir: dir, Sandbox: runner}
	res, err := runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), tool, args, nil)
	if err != nil {
		t.Fatalf("contained run: %v", err)
	}
	if runner.calls != 1 {
		t.Fatalf("sandbox runs = %d, want the call contained", runner.calls)
	}
	if got := resultText(res); !strings.Contains(got, "escape not granted") {
		t.Fatalf("contained escalation result must name the envelope, got %q", got)
	}

	// The gate granted the escape: the command runs as itself and the result
	// says so, so a later "why is this blocked?" is not asked of the sandbox.
	direct := &stubRunner{}
	tool = &BashTool{Dir: dir, Sandbox: direct}
	res, err = runBashCtx(t, agentcore.WithDirectGrant(context.Background()), tool, args, nil)
	if err != nil {
		t.Fatalf("direct run: %v", err)
	}
	if direct.calls != 0 {
		t.Fatalf("a granted escape must not go through the runner, calls=%d", direct.calls)
	}
	if got := resultText(res); !strings.Contains(got, "escape granted") {
		t.Fatalf("granted escalation result must name the envelope, got %q", got)
	}

	// An ordinary call carries no envelope noise: the line is about a request
	// the model made, not about every command.
	plain := &stubRunner{}
	tool = &BashTool{Dir: dir, Sandbox: plain}
	res, err = runBashCtx(t, context.Background(), tool, map[string]any{"command": "echo hi"}, nil)
	if err != nil {
		t.Fatalf("plain run: %v", err)
	}
	if got := resultText(res); strings.Contains(got, "escape") {
		t.Fatalf("an ordinary call must not mention the escape, got %q", got)
	}
}

// TestBashRequireEscalatedRunsDirect proves the request is not authorization:
// without a Direct grant it cannot run. An explicit decision from the gate
// permits a single direct invocation, without re-entering the sandbox.
func TestBashRequireEscalatedRunsDirect(t *testing.T) {
	dir := t.TempDir()
	runner := &stubRunner{}
	tool := &BashTool{Dir: dir, Sandbox: runner}
	args := map[string]any{
		"command":             "echo escalated",
		"sandbox_permissions": "require_escalated",
		"justification":       "needs a build cache outside the workspace",
	}
	res, err := runBashCtx(t, context.Background(), tool, args, nil)
	if err != nil || !strings.Contains(resultText(res), "requires explicit approval") {
		t.Fatalf("request without authorization ran or gave the wrong refusal: result=%q err=%v", resultText(res), err)
	}
	res, err = runBashCtx(t, agentcore.WithDirectGrant(context.Background()), tool, args, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("require_escalated must run direct, calls=%d", runner.calls)
	}
	if got := resultText(res); !strings.Contains(got, "escalated") {
		t.Fatalf("output = %q, want the direct command's output", got)
	}
}

// TestBashEscalationCannotBypassGateOrEnforce locks the security ordering: a
// keep-escalation request never defeats the permission gate's sandbox request
// (the gate saw the request in the args and still chose containment) nor
// GOLDER_SANDBOX=enforce (the user's explicit always-sandbox choice).
func TestBashEscalationCannotBypassGateOrEnforce(t *testing.T) {
	dir := t.TempDir()
	escalated := map[string]any{
		"command":             "echo escalated",
		"sandbox_permissions": "require_escalated",
		"justification":       "please",
	}

	// Gate request wins.
	gateRunner := &stubRunner{}
	gateTool := &BashTool{Dir: dir, Sandbox: gateRunner}
	ctx := agentcore.WithSandboxRequest(context.Background())
	if _, err := runBashCtx(t, ctx, gateTool, escalated, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if gateRunner.calls != 1 {
		t.Fatalf("gate sandbox request must win over escalation, calls=%d", gateRunner.calls)
	}

	// Enforce mode wins.
	enforceRunner := &stubRunner{}
	enforceTool := &BashTool{Dir: dir, Sandbox: enforceRunner, ForceSandbox: true}
	if _, err := runBashCtx(t, context.Background(), enforceTool, escalated, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if enforceRunner.calls != 1 {
		t.Fatalf("enforce mode must win over escalation, calls=%d", enforceRunner.calls)
	}
}

// TestBashSandboxDenialHint asserts a sandboxed failure whose output looks
// like a policy denial carries the escalation hint, and that a non-sandboxed
// failure does not.
func TestBashSandboxDenialHint(t *testing.T) {
	// The stub runner rewrites the command to a fixed echo, so drive the real
	// path with a real shell instead: no runner, but ForceSandbox + a failing
	// sandbox-shaped command. Simpler: run a command that emits EPERM-like
	// text while routed through the sandbox.
	dir := t.TempDir()
	runner := &stubRunner{}
	// stubRunner replaces the command with "echo sandboxed" (exit 0), so it
	// cannot exercise failures. Use a BashTool whose Sandbox is a runner that
	// preserves a failing command via the actual shell and a denied marker.
	tool := &BashTool{
		Dir:     dir,
		Sandbox: failingRunner{},
	}
	_, err := runBashErr(t, tool, map[string]any{"command": "true"})
	if err == nil {
		t.Fatal("expected a failure from the sandboxed probe")
	}
	if !strings.Contains(err.Error(), "require_escalated") {
		t.Errorf("sandbox denial should carry the escalation hint, got: %v", err)
	}
	if !strings.Contains(err.Error(), "false negatives") {
		t.Errorf("sandbox denial hint should warn about false-negative checks, got: %v", err)
	}
	_ = runner
}

// TestBashEscalationDeniedHint breaks the retry loop: a command that already
// carried require_escalated and still ran sandboxed must be told the request
// was not granted — not told to retry it again.
func TestBashEscalationDeniedHint(t *testing.T) {
	dir := t.TempDir()
	tool := &BashTool{
		Dir:          dir,
		Sandbox:      failingRunner{},
		ForceSandbox: true,
	}
	_, err := runBashErr(t, tool, map[string]any{
		"command":             "true",
		"sandbox_permissions": "require_escalated",
		"justification":       "please",
	})
	if err == nil {
		t.Fatal("expected a failure from the sandboxed probe")
	}
	if !strings.Contains(err.Error(), "was not granted") {
		t.Errorf("denied escalation hint missing, got: %v", err)
	}
	if strings.Contains(err.Error(), "retry it once with sandbox_permissions") {
		t.Errorf("denied escalation must not advise retrying the same request: %v", err)
	}
	if !strings.Contains(err.Error(), "false negatives") {
		t.Errorf("denied escalation hint should warn about false-negative checks, got: %v", err)
	}
}

// The auto hint describes bounded review without inventing a grant or asking
// the user to switch modes. Ask mode does not claim auto review is available.
func TestBashEscalationAutoNote(t *testing.T) {
	dir := t.TempDir()
	run := func(mode permissions.Mode) string {
		tool := &BashTool{
			Dir:         dir,
			Sandbox:     failingRunner{},
			Permissions: permissions.New(mode),
		}
		_, err := runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), tool, map[string]any{
			"command":             "true",
			"sandbox_permissions": "require_escalated",
			"justification":       "please",
		}, nil)
		if err == nil {
			t.Fatal("expected a failure from the sandboxed probe")
		}
		return err.Error()
	}
	if got := run(permissions.Auto); !strings.Contains(got, "auto mode") ||
		!strings.Contains(got, "one further automatic review") || !strings.Contains(got, "reviewer still decides") || strings.Contains(got, "/permissions to ask") {
		t.Errorf("auto denied hint should describe bounded review without a mode switch, got: %v", got)
	}
	if got := run(permissions.Ask); strings.Contains(got, "auto mode") || strings.Contains(got, "one further automatic review") {
		t.Errorf("ask denied hint must not promise auto review, got: %v", got)
	}
}

// countedRunner counts how many times a sandbox was built, so a test can tell a
// retry from a single run; every run fails denial-shaped, the way a real
// sandbox refuses a path outside the whitelist.
type countedRunner struct {
	runs int
}

func (c *countedRunner) SandboxArgv(shell, flag, _ string, _ string) ([]string, func(), error) {
	c.runs++
	return []string{shell, flag, "echo 'Operation not permitted' >&2; exit 1"}, func() {}, nil
}

func (c *countedRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	c.runs++
	return []string{argv[0], argv[1], "echo 'Operation not permitted' >&2; exit 1"}, func() {}, nil
}

// TestBashSandboxDenialOffersPathAndRetries: a path the sandbox refused is
// offered to the person at the moment the failure makes it concrete, and a yes
// re-runs the command with the path admitted — still contained, asked once.
func TestBashSandboxDenialOffersPathAndRetries(t *testing.T) {
	probe := func(t *testing.T, command string, answer func(path string) SandboxDenialAnswer) (*countedRunner, []string) {
		t.Helper()
		runner := &countedRunner{}
		var asked []string
		tool := &BashTool{
			Dir: t.TempDir(), Sandbox: runner, ForceSandbox: true,
			Permissions: permissions.New(permissions.Auto),
			OnSandboxDenied: func(_ context.Context, path, _ string) SandboxDenialAnswer {
				asked = append(asked, path)
				return answer(path)
			},
		}
		if _, err := runBashErr(t, tool, map[string]any{"command": command}); err == nil {
			t.Fatal("expected the sandboxed probe to fail")
		}
		return runner, asked
	}

	// A yes: one question, and the command runs a second time with the path in
	// the table (the retry's own failure does not re-open the question).
	runner, asked := probe(t, "go build -o /Volumes/External/build/out .", func(string) SandboxDenialAnswer {
		return SandboxDenialReAdmitted
	})
	if len(asked) != 1 || asked[0] != "/Volumes/External/build/out" {
		t.Fatalf("asked = %v, want the one path the command named", asked)
	}
	if runner.runs != 2 {
		t.Errorf("sandbox runs = %d, want a retry after the grant", runner.runs)
	}

	// A no: the failure stands, with one question and one run.
	runner, asked = probe(t, "go build -o /Volumes/External/build/out .", func(string) SandboxDenialAnswer {
		return SandboxDenialRefused
	})
	if len(asked) != 1 || runner.runs != 1 {
		t.Errorf("refusal: asked = %v, runs = %d, want one of each", asked, runner.runs)
	}

	// Nothing to offer: a command that names no path never opens the question.
	runner, asked = probe(t, "make", func(string) SandboxDenialAnswer { return SandboxDenialReAdmitted })
	if len(asked) != 0 || runner.runs != 1 {
		t.Errorf("no path: asked = %v, runs = %d, want no question and one run", asked, runner.runs)
	}
}

// failingRunner simulates a sandbox whose command fails with a denial-shaped
// message (the shape a real sandbox-exec/bwrap refusal produces).
type failingRunner struct{}

func (failingRunner) SandboxArgv(shell, flag, command, dir string) ([]string, func(), error) {
	return []string{shell, flag, "echo 'Operation not permitted' >&2; exit 1"}, func() {}, nil
}

func (failingRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	return []string{argv[0], argv[1], "echo 'Operation not permitted' >&2; exit 1"}, func() {}, nil
}

const gitPushFailureOutput = "arbitrary Git failure wording"

type gitPushFailingRunner struct{}

func (gitPushFailingRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	return []string{shell, flag, `printf "%s\n" "` + gitPushFailureOutput + `" >&2; exit 1`}, func() {}, nil
}

func (gitPushFailingRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	return []string{argv[0], argv[1], `printf "%s\n" "` + gitPushFailureOutput + `" >&2; exit 1`}, func() {}, nil
}

func TestBashEverySandboxedGitPushFailureGetsOneEscalationHint(t *testing.T) {
	tool := &BashTool{Dir: t.TempDir(), Sandbox: gitPushFailingRunner{}}
	_, err := runBashErr(t, tool, map[string]any{"command": "cd ../annotation-workbench && git push origin main"})
	if err == nil {
		t.Fatal("expected the simulated Git push failure")
	}
	for _, want := range []string{"git -C <repo> push", `network="on"`, `sandbox_permissions="require_escalated"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Git push hint missing %q: %v", want, err)
		}
	}

	_, err = runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), tool, map[string]any{
		"command":             "git -C ../annotation-workbench push origin main",
		"sandbox_permissions": "require_escalated",
		"justification":       "use the host Git credential helper",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "request was not granted") {
		t.Fatalf("contained escalation must explain the refusal, got: %v", err)
	}
	if strings.Contains(err.Error(), "retry once") {
		t.Fatalf("contained escalation must not invite the same retry: %v", err)
	}

	_, err = runBashErr(t, tool, map[string]any{"command": "git status"})
	if err == nil {
		t.Fatal("expected the simulated non-push failure")
	}
	if strings.Contains(err.Error(), "git push:") || strings.Contains(err.Error(), "require_escalated") {
		t.Fatalf("a failed non-push command received the push hint: %v", err)
	}
}

// TestBashNonSandboxFailureHasNoHint asserts an unsandboxed failure is not
// labelled as a sandbox denial.
func TestBashNonSandboxFailureHasNoHint(t *testing.T) {
	dir := t.TempDir()
	tool := &BashTool{Dir: dir, Permissions: permissions.New(permissions.FullAccess)}
	_, err := runBashErr(t, tool, map[string]any{"command": "echo 'Operation not permitted' >&2; exit 1"})
	if err == nil {
		t.Fatal("expected a failure")
	}
	if strings.Contains(err.Error(), "sandboxed: this failure looks like sandbox policy") {
		t.Errorf("unsandboxed failure must not carry the sandbox hint: %v", err)
	}
}

// TestLooksSandboxDenied locks the marker matching.
func TestLooksSandboxDenied(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"bash: /Users/x/y: Operation not permitted", true},
		{"curl: (7) Failed to connect", false},
		{"mkdir: cannot create directory: Read-only file system", true},
		{"grep: no matches found", false},
		{"sandbox-exec: file-write denied", true},
	}
	for _, c := range cases {
		if got := looksSandboxDenied(c.out); got != c.want {
			t.Errorf("looksSandboxDenied(%q) = %v, want %v", c.out, got, c.want)
		}
	}
}

// TestLooksPTYUnavailable locks the marker matching: a PTY exhaustion message
// is recognised, while ordinary output that merely mentions a pty is not.
func TestLooksPTYUnavailable(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"The system has no more ptys.  Ask your system administrator to create more.", true},
		{"expect: out of ptys", true},
		{"failed to allocate pty: No such file or directory", true},
		{"failed to create PTY: operation not permitted", true},
		{"open /dev/ptmx: permission denied", true},
		{"open pty slave /dev/ttys001: operation not permitted", true},
		{"cannot allocate pty", true},
		{"tests passed; pty helpers skipped", false},
		{"open /dev/ptmx: simulated diagnostic", false},
		{"bash: /Users/x/y: Operation not permitted", false},
	}
	for _, c := range cases {
		if got := looksPTYUnavailable(c.out); got != c.want {
			t.Errorf("looksPTYUnavailable(%q) = %v, want %v", c.out, got, c.want)
		}
	}
}

// ptyRunner simulates a sandbox whose command cannot get a pseudo-terminal —
// the shape expect prints when the environment has no PTYs left.
type ptyRunner struct{}

const ptyUnavailableOutput = "The system has no more ptys.  Ask your system administrator to create more."

func (ptyRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	return []string{shell, flag, "echo '" + ptyUnavailableOutput + "' >&2; exit 1"}, func() {}, nil
}

func (ptyRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	return []string{argv[0], argv[1], "echo '" + ptyUnavailableOutput + "' >&2; exit 1"}, func() {}, nil
}

type ptyDeniedRunner struct{ runs int }

func (r *ptyDeniedRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	r.runs++
	return []string{shell, flag, "echo 'failed to create PTY: operation not permitted' >&2; exit 1"}, func() {}, nil
}

func (r *ptyDeniedRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	r.runs++
	return []string{argv[0], argv[1], "echo 'failed to create PTY: operation not permitted' >&2; exit 1"}, func() {}, nil
}

// The first sandboxed PTY failure may request a reviewed retry; a contained
// request, enforced sandbox, or failed unconfined attempt must not loop.
func TestBashPTYUnavailableHint(t *testing.T) {
	tool := &BashTool{Dir: t.TempDir(), Sandbox: ptyRunner{}}
	_, err := runBashErr(t, tool, map[string]any{"command": "expect -c 'spawn true'"})
	if err == nil {
		t.Fatal("expected the simulated PTY failure")
	}
	for _, want := range []string{"pseudo-terminal", `sandbox_permissions="require_escalated"`, "normal reviewer", "safe to repeat", "Omit any toolchain profile"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("PTY failure missing %q: %v", want, err)
		}
	}
	_, err = runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), &BashTool{Dir: t.TempDir(), Sandbox: ptyRunner{}}, map[string]any{
		"command": "expect -c 'spawn true'", "sandbox_permissions": "require_escalated", "justification": "test",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "not granted") || !strings.Contains(err.Error(), "bounded re-review") || !strings.Contains(err.Error(), "unknown effects") {
		t.Fatalf("contained escalation did not describe bounded review: %v", err)
	}
	_, err = runBashErr(t, &BashTool{Dir: t.TempDir(), Sandbox: ptyRunner{}, ForceSandbox: true}, map[string]any{"command": "expect -c 'spawn true'", "sandbox_permissions": "require_escalated", "justification": "test"})
	if err == nil || !strings.Contains(err.Error(), "enforced sandbox") || strings.Contains(err.Error(), `sandbox_permissions="require_escalated"`) {
		t.Fatalf("enforced sandbox offered an escape: %v", err)
	}
	args := map[string]any{"command": "printf 'failed to create PTY: operation not permitted\\n' >&2; exit 1", "sandbox_permissions": "require_escalated", "justification": "test"}
	_, err = runBashCtx(t, agentcore.WithDirectGrant(context.Background()), &BashTool{Dir: t.TempDir(), Sandbox: ptyRunner{}}, args, nil)
	if err == nil || !strings.Contains(err.Error(), "without a command sandbox wrapper") || !strings.Contains(err.Error(), "stop and report") {
		t.Fatalf("unconfined failure did not stop: %v", err)
	}
}

func TestBashPTYDenialDoesNotRetryOrOfferADevicePath(t *testing.T) {
	runner := &ptyDeniedRunner{}
	asked := 0
	tool := &BashTool{
		Dir: t.TempDir(), Sandbox: runner,
		OnSandboxDenied: func(_ context.Context, _, _ string) SandboxDenialAnswer {
			asked++
			return SandboxDenialReAdmitted
		},
	}
	args := map[string]any{"command": "go test ./example"}
	res, err := runBashCtx(t, context.Background(), tool, args, nil)
	if err == nil || !strings.Contains(err.Error(), `sandbox_permissions="require_escalated"`) {
		t.Fatalf("missing reviewed retry guidance: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	if runner.runs != 1 || asked != 0 || details["ptyUnavailable"] != true || details["envelope"] != "sandbox" {
		t.Fatalf("runs=%d path prompts=%d details=%v", runner.runs, asked, details)
	}
}

func TestPTYStartFailureReportsIntendedEnvelopeWithoutClaimingExecution(t *testing.T) {
	res := ptyStartFailure(errors.New("open /dev/ptmx: operation not permitted"), true, false, false)
	details, _ := res.Details.(map[string]any)
	if !res.IsError || details["ptyUnavailable"] != true || details["commandStarted"] != false || details["intendedEnvelope"] != "sandbox" {
		t.Fatalf("startup failure metadata = %+v", res)
	}
	if _, ok := details["envelope"]; ok || !strings.Contains(resultText(res), "parent process") {
		t.Fatalf("startup failure claimed execution or omitted its limitation: %+v", res)
	}
}

func TestBashPTYFailureWithGoProfileKeepsReviewedRetryHint(t *testing.T) {
	plan := toolchain.Plan{Name: "go", Binding: "bound", Executable: "/usr/local/go/bin/go"}
	runner := &ptyDeniedRunner{}
	tool := &BashTool{
		Dir: t.TempDir(), Sandbox: runner, Permissions: permissions.New(permissions.Auto),
		ResolveToolchain: func(context.Context, string, string) (toolchain.Plan, error) { return plan, nil },
	}
	ctx := agentcore.WithToolchainGrant(context.Background(), agentcore.ToolchainGrant{Name: plan.Name, Binding: plan.Binding, Executable: plan.Executable})
	_, err := runBashCtx(t, ctx, tool, map[string]any{"command": "go test ./example", "profile": "go"}, nil)
	if err == nil || !strings.Contains(err.Error(), `sandbox_permissions="require_escalated"`) || !strings.Contains(err.Error(), "Omit any toolchain profile") || runner.runs != 1 {
		t.Fatalf("profile PTY failure: runs=%d err=%v", runner.runs, err)
	}
}

// runBashErr is the error-returning sibling of runBash for failure assertions.
func runBashErr(t *testing.T, tool *BashTool, args map[string]any) (string, error) {
	t.Helper()
	res, err := runBashCtx(t, context.Background(), tool, args, nil)
	return resultText(res), err
}
