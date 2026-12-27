// This file implements the bash tool: run a shell command under a managed
// session (internal/execsess), streaming stdout/stderr back as
// tool_execution_update partials. A command that finishes within its yield
// window returns its output directly; one that is still running hands back a
// bash_id the model polls with write_stdin. A non-zero exit is surfaced as an
// error (isError) whose message carries the captured output.
package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/resourceguard"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/toolchain"
)

// bashMaxOutputBytes caps how many bytes of combined stdout/stderr one result
// returns to the model. A single command can emit megabytes (build logs, a big
// cat), which would otherwise flow into context whole and blow the window.
// Output past this size is truncated to a head + tail preview (see
// truncateBashOutput), mirroring search's "[truncated …]" convention. The
// session's own buffer is bounded separately and larger (execsess.OutputCapBytes).
const bashMaxOutputBytes = 30_000

const (
	// bashDefaultYield is how long a bash call waits for its command to finish
	// before returning a session id for the still-running process.
	bashDefaultYield = 10 * time.Second
	// bashMinYield / bashMaxYield clamp a caller-supplied yield_time_ms.
	bashMinYield = 250 * time.Millisecond
	bashMaxYield = 30 * time.Second
	// bashMaxTimeout caps an explicit timeout_ms hard deadline.
	bashMaxTimeout = 10 * time.Minute
	// interruptChar is the Ctrl-C byte write_stdin accepts; interruptHint is
	// its escaped, model-facing spelling.
	interruptChar = "\u0003"
	interruptHint = `\u0003`
)

// truncateBashOutput caps s at bashMaxOutputBytes using the shared
// truncateToBudget idiom (head + "[truncated N bytes]" marker + tail, cut on
// UTF-8 rune boundaries). It is the bash tool's own inner cap; the executor
// layer applies a separate, uniform outer budget afterward.
func truncateBashOutput(s string) string {
	return truncateToBudget(s, bashMaxOutputBytes)
}

// BashTool runs shell commands. Dir bounds the working directory (empty = the
// process CWD). Shell selects the interpreter (empty = "bash -c").
type BashTool struct {
	// Dir is the working directory for commands. Empty uses the process CWD.
	Dir string
	// Shell is the interpreter path. Empty resolves the platform default:
	// bash -c on POSIX, and Git Bash -> PowerShell -> cmd on Windows.
	Shell string
	// Sessions tracks running commands so they can be polled and killed.
	// Production always wires one shared manager (BuiltinTools); tests may
	// omit it and get a private manager per tool.
	Sessions *execsess.Manager
	// Permissions, when set, is the live approval mode. Read-only blocks every
	// command here too (the gate normally does it first; this covers paths
	// without a gate, e.g. in-process sub-agents), full-access skips grading,
	// and an auto-mode reviewer failure routes the command into the sandbox
	// instead of letting it run unisolated.
	Permissions *permissions.State
	// OnSandboxDenied, when set, is asked before a sandbox-denied command gives
	// up: the sandbox refused a path this command needs, and the person may want
	// to re-admit it — or to run this one command without the sandbox at all.
	// It receives the path (already extracted from the command and its
	// justification) and the command line the question is about, and reports
	// what was granted (see SandboxDenialAnswer). Wired by the drivers through
	// cli/run, so the question is literally the same one the refused-escape
	// dialog asks; a nil hook keeps the old behavior (the denial is labelled for
	// the model, nobody is interrupted).
	OnSandboxDenied func(ctx context.Context, path, summary string) SandboxDenialAnswer
	// deniedAsked is this tool's once-per-path memo for that question, the same
	// rule the gate applies: asked and answered is answered.
	deniedAsked judge.OnceSet
	// Sandbox builds the sandboxed argv for a command. Nil means no isolation
	// is available: sandbox-tier commands run directly (the gate already
	// prompted for them).
	Sandbox SandboxRunner
	// InspectOnly keeps managed agents' shell commands in a read-only OS
	// sandbox. Repository mutations go through their write-lease-aware tools.
	InspectOnly bool
	// ForceSandbox routes every foreground command through Sandbox
	// (GOLDER_SANDBOX=enforce) and fails closed when Sandbox is nil.
	ForceSandbox bool
	// RequireSandbox is set where isolation IS the default (a platform with a
	// sandbox implementation, and GOLDER_SANDBOX not off). With it set, a
	// missing runner fails closed rather than silently running unconfined;
	// where isolation was never implemented (Windows) it stays false, and the
	// command runs directly as it always did.
	RequireSandbox bool
	// ResolveToolchain is host wiring/test injection, never a tool argument.
	ResolveToolchain func(context.Context, string, string) (toolchain.Plan, error)
	// sessionsMu guards the lazy Sessions fallback in manager(). Production
	// wires one manager before any call runs (BuiltinTools shares it with
	// write_stdin); the lock exists for direct callers, and because bash is
	// ToolExecutionParallel — two commands in one batch reach manager() at the
	// same time.
	sessionsMu sync.Mutex
}

// SandboxDenialAnswer is what came back from the question a sandbox denial puts
// to the person: re-admit the refused path (the command still runs contained),
// or refuse. Leaving the sandbox is a different request — the model asks for it
// with sandbox_permissions=require_escalated, and the level decides it — so the
// denial recovery cannot smuggle an unconfined run in through a second answer.
type SandboxDenialAnswer int

const (
	// SandboxDenialRefused: nothing was granted. The original failure stands,
	// with its labelling for the model.
	SandboxDenialRefused SandboxDenialAnswer = iota
	// SandboxDenialReAdmitted: the refused path is registered, so re-running the
	// command inside the sandbox can now reach it.
	SandboxDenialReAdmitted
)

// SandboxRunner builds a sandboxed argv for one shell invocation: argv[0] is
// the executable, argv[1:] its args. dir is advisory (the caller keeps
// cmd.Dir); cleanup removes any generated profile and runs once the session
// exits. It is a local interface so agenttool stays free of platform imports:
// internal/seatbelt satisfies it structurally and the cli layer injects it.
type SandboxRunner interface {
	SandboxArgv(shell, flag, command, dir string) (argv []string, cleanup func(), err error)
	SandboxCall(argv []string, dir string, policy seatbelt.CallPolicy) (sandboxed []string, cleanup func(), err error)
}

// manager returns the tool's session manager, creating a private one when the
// tool was constructed without wiring (tests, direct callers).
func (t *BashTool) manager() *execsess.Manager {
	t.sessionsMu.Lock()
	defer t.sessionsMu.Unlock()
	if t.Sessions == nil {
		t.Sessions = execsess.NewManager()
	}
	return t.Sessions
}

// StopSessions terminates every still-running session this tool spawned. It
// lets a driver drop a tool set (sub-agent teardown) without leaking OS
// processes.
func (t *BashTool) StopSessions() {
	t.sessionsMu.Lock()
	m := t.Sessions
	t.sessionsMu.Unlock()
	if m != nil {
		m.KillAll()
	}
}

// sandboxRoute chooses the execution envelope, NOT whether the command may
// execute. Approval is settled by the three gates. Every approved bash call
// runs confined by default, regardless of command text or risk level. Only an
// explicitly authorized Direct grant, or the user's full-access mode, permits a bare
// shell. A model's require_escalated argument is never itself an authorization.
func (t *BashTool) sandboxRoute(ctx context.Context, perms string) (sandbox bool, block string) {
	if t.Permissions != nil {
		switch t.Permissions.Mode() {
		case permissions.ReadOnly:
			return false, "bash: blocked by read-only permissions mode (/permissions to change)"
		case permissions.FullAccess:
			if !t.InspectOnly {
				return false, ""
			}
		}
	}
	if t.InspectOnly {
		return true, ""
	}
	// enforce (ForceSandbox) is checked before the envelope on purpose: the
	// ladder's strictest setting is a promise about EVERY call, and an
	// enumerable command is exactly the case it is meant to cover.
	if t.ForceSandbox {
		return true, ""
	}
	if agentcore.DirectGrantedFromContext(ctx) && !agentcore.SandboxRequestedFromContext(ctx) {
		return false, ""
	}
	// The gate's envelope: everything this command touches is readable from its
	// text, so the sandbox adds nothing it can enforce and its whitelist would
	// refuse the credentials the call legitimately needs (see judge/envelope.go).
	if _, ok := agentcore.BareEnvelopeFromContext(ctx); ok && !agentcore.SandboxRequestedFromContext(ctx) {
		return false, ""
	}
	if strings.EqualFold(strings.TrimSpace(perms), sandboxPermissionEscalated) &&
		!agentcore.SandboxRequestedFromContext(ctx) {
		return false, "bash: running outside the sandbox requires explicit approval; the command was not run"
	}
	if t.Sandbox == nil {
		if t.RequireSandbox {
			return false, "bash: no OS sandbox runner available; refusing to run unconfined (install bubblewrap, use full-access, or approve an explicit one-call escape)"
		}
		return false, ""
	}
	return true, ""
}

// sandboxArgv resolves the executable argv for a command: the direct
// interpreter by default, or the sandboxed argv when routing says so. ok=false
// with a message means the call must not run; ok=false with an empty message
// means run directly (auto mode without a runner: the gate already prompted).
// sandboxed reports whether the returned argv goes through the OS sandbox, so
// the result builder can label sandbox-shaped failures for the model.
func (t *BashTool) sandboxArgv(ctx context.Context, shell shellSpec, command, perms string, tty bool) (argv []string, cleanup func(), msg string, ok bool, sandboxed bool) {
	argv = shell.argv(command)
	sandbox, block := t.sandboxRoute(ctx, perms)
	if block != "" {
		return nil, nil, block, false, false
	}
	if !sandbox {
		return argv, nil, "", true, false
	}
	if t.Sandbox == nil {
		return nil, nil, "bash: no OS sandbox runner is available; the command was not run. Install a platform sandbox, use full-access, or approve an explicit one-call escape", false, false
	}
	if t.InspectOnly {
		env, err := exec.LookPath("env")
		if err != nil {
			return nil, nil, "bash: cannot start a managed shell without a scrubbed environment", false, false
		}
		// Do not expose provider secrets or the worker pane's daemon token.
		clean := []string{env, "-i", "PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "TMPDIR=" + os.TempDir()}
		argv = append(append(clean, presentationEnv()...), argv...)
	}
	// execsess allocates the child's controlling PTY before starting this argv.
	// On macOS OwnTerminal routes it through the trusted bootstrap so terminal
	// ioctls are bound to that PTY, never to the launching application's TTY.
	policy := seatbelt.CallPolicy{Network: agentcore.NetworkGrantedFromContext(ctx), OwnTerminal: tty}
	if t.InspectOnly {
		policy.ReadOnlyFilesystem = true
	}
	seatbelt.RefusedPaths(&policy)
	if p := agentcore.ReadGrantFromContext(ctx); p != "" {
		// A one-call read grant on a directory is a subtree: the tool-level
		// check already treats children as covered, and a literal mount here
		// would deny every one of them.
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			policy.ReadDirs = []string{p}
		} else {
			policy.ReadFiles = []string{p}
		}
	}
	if p := agentcore.WriteGrantFromContext(ctx); p != "" {
		// A one-call write grant is still a sandbox allow, not an escape. A
		// directory must be a subtree rule: allowing the directory literal would
		// not permit removing or creating its children.
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			policy.WriteDirs = []string{p}
		} else {
			policy.WriteFiles = []string{p}
		}
	}
	if grant, ok := agentcore.ToolchainGrantFromContext(ctx); ok {
		policy.ReadDirs = append(policy.ReadDirs, grant.ReadDirs...)
		policy.WriteDirs = append(policy.WriteDirs, grant.WriteDirs...)
		policy.ReadFiles = append(policy.ReadFiles, grant.ReadFiles...)
	}
	sa, cl, err := t.Sandbox.SandboxCall(argv, t.Dir, policy)
	if err != nil {
		return nil, nil, fmt.Sprintf("bash: the sandbox could not be created (%v); the command was not run. Check the platform sandbox, or approve an explicit one-call escape", err), false, false
	}
	return sa, cl, "", true, true
}

// bashToolArgs is the decoded argument shape for BashTool.
type bashToolArgs struct {
	// Command is the shell command line to run.
	Command string `json:"command"`
	Profile string `json:"profile,omitempty"`
	// Network asks the authorization gate for outbound access inside the file
	// sandbox. "on" is a request, NOT an entitlement; the gate's one-call
	// network grant is required before execution.
	Network string `json:"network,omitempty"`
	// TimeoutMs is an optional hard deadline in milliseconds: the command is
	// killed when it elapses. 0 (the default) means no deadline.
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// YieldMs overrides how long to wait for the command to finish before
	// returning a session id. 0 uses bashDefaultYield.
	YieldMs int `json:"yield_time_ms,omitempty"`
	// TTY runs the command on a pseudo-terminal, making its stdin writable
	// with arbitrary input via write_stdin (interactive programs).
	TTY bool `json:"tty,omitempty"`
	// SandboxPermissions is the per-command sandbox override (codex parity):
	// "use_default" runs under the turn's routing; "require_escalated" asks to
	// run OUTSIDE the sandbox, which the permission gate must approve — the
	// model asks, the user (or the auto reviewer) decides. Justification is
	// surfaced in that approval prompt.
	SandboxPermissions string `json:"sandbox_permissions,omitempty"`
	// Justification is the user-facing reason for a require_escalated request.
	Justification string `json:"justification,omitempty"`
}

// Name implements AgentTool.
func (t *BashTool) Name() string { return "bash" }

// Description implements AgentTool.
func (t *BashTool) Description() string {
	description := "Run a shell command, streaming stdout/stderr. If it is still running " +
		"after yield_time_ms (default 10s) it keeps running as a session and the " +
		"result carries a bash_id: read more output with write_stdin, and send " +
		"chars \"" + interruptHint + "\" (Ctrl-C) to interrupt it. timeout_ms is a " +
		"hard deadline that kills the command (capped at 10 minutes). Commands run " +
		"inside an OS sandbox by default (writes confined to the workspace and temp dir, " +
		"network off). Set network=on for a call that needs outbound access, such as " +
		"git push or a package download: the authorization gate decides execution " +
		"AND network in one review, keeping the file sandbox. For one literal git push " +
		"(including another repository written as git -C <repo> push), " +
		"the gate resolves the effective push remote from local Git config without network; " +
		"a resolved SSH or HTTPS transport with a bound pre-push hook becomes a " +
		"binding-checked one-call outside-sandbox need for Git authentication. Do not add " +
		"require_escalated merely to explain such a remote. Do not wrap a push in " +
		"cd <repo> && git push: shell chaining intentionally prevents deterministic remote " +
		"resolution. If any git push exits non-zero inside the sandbox, request exactly one " +
		"outside-sandbox retry regardless of its error wording. A sandbox denial is " +
		"labelled in the output — when a command legitimately needs files the " +
		"sandbox denies, retry it with " +
		"sandbox_permissions=\"require_escalated\" plus a short justification, which " +
		"asks for a one-call escape (the reviewer decides that under auto, the user " +
		"under ask; a declined request leaves the command in the sandbox). Network " +
		"access alone never requires " +
		"running outside the sandbox. If a sandboxed command cannot allocate a PTY, " +
		"a safe-to-repeat command may request one reviewed outside-sandbox retry; " +
		"a request is not an approval and must not bypass the gate. Set tty=true " +
		"for interactive programs whose stdin must be written (a REPL, a pager, a " +
		"prompt). The tool has no \"description\" argument: put a short reason in " +
		"justification. A non-zero " +
		"exit code is reported as an error. On Windows the command runs under a real " +
		"Git Bash when one is installed, else PowerShell, else cmd — prefer portable " +
		"commands. The System32 WSL launcher stub is not treated as bash."
	if DefaultResourceAdmission() != nil {
		description += " A shared resource guard may queue or stop managed commands under memory pressure; resource_exceeded and cleanup_incomplete require inspecting effects, never automatic replay. If the guard is unavailable, the command is not started."
	}
	return description
}

// Schema implements AgentTool.
func (t *BashTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "command":    {"type": "string", "description": "Shell command line to run."},
	    "network": {"type": "string", "enum": ["off", "on"], "description": "Outbound network access for THIS invocation inside the file sandbox. Default off. For git push/fetch, curl or package downloads, request on; the authorization gate must approve it alongside execution. This does not allow reading additional files."},
	    "profile": {"type":"string","enum":["go","go-download"],"description":"Explicit scoped toolchain capability request. go reads installed SDK/modules and writes build cache; go-download additionally writes module cache. No network or sandbox escape is implied. Do not combine with require_escalated."},
    "timeout_ms": {"type": "integer", "description": "Hard deadline in milliseconds; the command is killed when it elapses (capped at 10 minutes). Omit for no deadline.", "minimum": 0},
    "yield_time_ms": {"type": "integer", "description": "How long to wait for the command to finish before returning a bash_id for a running session. Defaults to 10000 ms (capped at 30000).", "minimum": 0},
    "tty": {"type": "boolean", "description": "Run the command on a pseudo-terminal so its stdin can be written via write_stdin (interactive programs). Defaults to false (pipes)."},
	    "sandbox_permissions": {"type": "string", "enum": ["use_default", "require_escalated"], "description": "Per-command file sandbox override. Defaults to use_default. Set require_escalated only if a legitimate call needs FILE access the sandbox denies (e.g. a build cache outside the project); it asks for a one-call sandbox escape, decided by the reviewer under auto and by the user under ask. For network use network=on instead."},
    "justification": {"type": "string", "description": "User-facing reason for a require_escalated request; omit otherwise. This tool has no 'description' field."}
  },
  "required": ["command"],
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Shell calls batch in parallel, matching
// codex: there the shell is a shareable tool (supports_parallel_tool_calls =
// true, dispatched under a read lock) and the exclusive lock belongs to the
// editing tools, which act as barriers. Here that division is the grouping
// rule: apply_patch is sequential and stands alone, bash shares a concurrent
// group with its neighbours. Two shell commands ordered against each other
// must therefore be split across messages, or chained inside one call (the
// batching guide says so). What makes sharing safe: each call owns its process
// and its session, the session manager and per-session buffers are
// mutex-guarded, and a sandbox profile is written per call.
func (t *BashTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// shellLookPath resolves a program on PATH. It is a package var so tests can
// simulate a Windows box with or without bash installed.
var shellLookPath = exec.LookPath

// sandboxPermissionEscalated is the bash-tool argument value that asks to run
// the command outside the sandbox (codex's "require_escalated"). The model sets
// it; the permission gate decides, so this is a request, not a grant.
const sandboxPermissionEscalated = "require_escalated"

// looksSandboxDenied reports whether a sandboxed command's output looks like a
// sandbox denial rather than an ordinary command failure. exitCode must be
// non-zero; the caller only consults this for failed sandboxed runs. The
// signatures live in judge, beside the path extraction that reads the same
// lines, so one list both recognizes a denial and describes it.
func looksSandboxDenied(output string) bool {
	return judge.LooksSandboxDenied(output)
}

// sandboxFalseNegativeNote warns the model that sandbox-denied file checks can
// masquerade as ordinary results: a denied stat looks exactly like a missing
// file (test -e / ls), and rm -f exits 0 without deleting. It rides on both
// escalation hints so the model never reports a deletion (or a missing file)
// as fact based on the very checks the sandbox distorts.
const sandboxFalseNegativeNote = " Note: sandbox-denied file checks are false negatives — a denied stat looks like a missing file (test -e, ls), and rm -f can exit 0 without deleting anything. Do not report a deletion or a missing file as fact from those checks; when it matters, tell the user what to verify outside the sandbox."

// sandboxEscalationHint is appended to a sandboxed failure that looks like a
// denial. It tells the model exactly what the situation is and how to proceed,
// mirroring codex's guidance to retry with escalation when the sandbox (not the
// command) is the blocker.
const sandboxEscalationHint = "\n[sandboxed: this failure looks like sandbox policy; writes are confined to the project and TMPDIR, and network access is decided separately. If the command is legitimate and needs access the sandbox denies, request one reviewed retry with sandbox_permissions=\"require_escalated\" and a short justification. The reviewer decides under auto and the user under ask. Prefer a path-scoped grant when appropriate; never replay unknown effects. The gate may reconsider a bounded request before execution; if it blocks the request or an outside-sandbox run fails, stop.]" + sandboxFalseNegativeNote

// Do not guess how many reviews the gate performed or who decided. A failed
// contained call can supply new evidence, but never authorizes its own retry.
const sandboxEscalationDeniedHint = "\n[sandboxed: sandbox_permissions=\"require_escalated\" was not granted, so this command ran inside the sandbox. Check the authorization result and execution state. Never replay unknown or partial effects, repeat a user-declined request, or assume an escape was authorized.]" + sandboxFalseNegativeNote

// sandboxEscalationAutoNote is appended to the denied hint when the run is in
// auto mode. The gate bounds reviews and may reconsider one exact request with
// observed failure evidence; the tool must not invent a grant or a review count.
const sandboxEscalationAutoNote = " In auto mode, an exact safe-to-repeat request may receive one further automatic review with its observed failure evidence; the gate enforces the review limit and the reviewer still decides. If the request is blocked or the outside-sandbox run fails, stop. Prefer a scoped path grant when it resolves the actual denial."

// An enforced or inspect-only sandbox has no one-call escape to re-review.
const sandboxEnforcedHint = "\n[sandboxed: outside-sandbox execution was not granted; enforced or inspect-only containment does not permit a one-call escape. Report the limitation or use an approach that remains inside the sandbox.]"

// gitPushFailureHint is based only on the parsed command and exit status, never
// on Git's localized/platform-specific stderr. One outside retry is requested
// for every sandboxed push that exits non-zero. The wording does not claim that
// no remote refs changed: a multi-ref push can partially succeed and still fail.
const gitPushFailureHint = "\n[git push: this push exited non-zero inside the sandbox. Do not inspect the error wording to decide whether to escalate. For another repository, rewrite `cd <repo> && git push ...` as one literal `git -C <repo> push ...` so the gate can resolve the effective remote, then retry exactly once with network=\"on\" and sandbox_permissions=\"require_escalated\" plus a short justification. The reviewer decides under auto and the user under ask. Do not assume that no remote refs changed merely from the non-zero exit. If the escape is not granted or the outside-sandbox retry also fails, stop and report the failure.]"

// A contained push can provide evidence for the bounded approval flow. It
// cannot prove that no remote refs changed and must not be blindly replayed.
const gitPushEscalationDeniedHint = "\n[git push: the outside-sandbox request was not granted and the contained push exited non-zero. Remote refs may have changed; inspect the outcome before any further execution. In auto, a matching safe-to-repeat request may receive one bounded re-review with the failure evidence, but no outside execution is authorized unless the gate grants it. Stop if the gate blocks the request or an outside-sandbox run fails.]"

// looksRGMissing reports whether a failed command's output says ripgrep is not
// installed. Only the failure path consults it.
//
// The shapes were measured on this tool's unix shells: bash prints
// "bash: rg: command not found", zsh prints "zsh:1: command not found: rg",
// dash — which is /bin/sh on Debian and Ubuntu, so `sh -c` and #!/bin/sh
// scripts land here — prints "/bin/dash: 1: rg: not found", and a shell with
// PATH unset prints "rg: No such file or directory". Each names rg explicitly,
// which is what keeps the match from firing on some other missing program; a
// shell with different wording simply does not get the hint (fail-quiet, never
// a wrong claim).
//
// Two markers are anchored rather than searched for anywhere in the line. The
// PATH-unset shape starts a line, so a grep that failed on a file literally
// named `rg` ("grep: rg: No such file or directory") is not read as ripgrep
// being missing; the dash shape ends a line, because that is where dash puts
// it, while a program mentioning rg mid-sentence ("plugin rg: not found in
// registry") does not end there.
func looksRGMissing(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		lower := strings.ToLower(strings.TrimSpace(line))
		switch {
		case lower == "":
			continue
		case strings.Contains(lower, "rg: command not found"),
			strings.Contains(lower, "command not found: rg"),
			strings.HasSuffix(lower, "rg: not found"),
			strings.HasPrefix(lower, "rg: no such file or directory"):
			return true
		}
	}
	return false
}

// rgMissingHint answers the machine where ripgrep is absent, which is the one
// case the search guidance cannot help with: the grep and find tools are
// ripgrep-backed, so they fail there too, and the only route left is the
// shell's own grep/find. Without this the model tends to retry `rg`, then try
// the grep tool (which fails with an install hint), and only then fall back —
// three turns for something the environment block already knows.
const rgMissingHint = "\n[ripgrep is not installed on this machine. The grep and find tools cannot run either (they are ripgrep-backed), so use the shell's own grep/find for this and later searches — e.g. `grep -rn \"pattern\" .` and `find . -name '*.go'`. Installing ripgrep (macOS: brew install ripgrep, Debian/Ubuntu: apt install ripgrep) restores the faster tools.]"

// looksPTYUnavailable reports whether a failed command could not get a
// pseudo-terminal. The shapes are the ones a tool like expect prints when the
// environment has no PTYs left ("The system has no more ptys", "out of ptys",
// "failed to allocate pty"); the match is deliberately narrow so ordinary
// output mentioning a pty does not get the hint.
func looksPTYUnavailable(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range []string{
		"no more ptys",
		"out of ptys",
		"no ptys available",
		"failed to allocate pty",
		"failed to create pty:",
		"failed to open pty:",
		"cannot allocate pty",
		"could not allocate pty",
		"unable to allocate pty",
		"pty allocation failed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "open /dev/ptmx:") || strings.Contains(lower, "open pty slave ") {
		return strings.Contains(lower, "operation not permitted") || strings.Contains(lower, "permission denied")
	}
	return false
}

// PTY output is evidence of a capability failure, not proof that an escape
// will fix it. Only the ordinary permission gate can authorize another call.
func ptyUnavailableHint(sandboxed, requested, enforced bool) string {
	switch {
	case !sandboxed:
		return "\n[pty: a pseudo-terminal could not be allocated without a command sandbox wrapper. An outer sandbox, host restriction or PTY exhaustion may still be responsible; stop and report the failure.]"
	case enforced:
		return "\n[pty: the command is in enforced sandbox mode, which does not allow a one-call escape. Report the limitation or use an in-process test.]"
	case requested:
		return "\n[pty: outside-sandbox execution was not granted and the command remained sandboxed. In auto, one bounded re-review may be available when this failure is observed and a retry is safe; the gate decides and never treats the failure as authorization. Do not repeat a user-declined request or replay unknown effects. If the gate blocks the request or an outside-sandbox run fails, stop and report it.]"
	default:
		return "\n[pty: a pseudo-terminal could not be allocated in a sandboxed command or its startup. If sandbox restrictions may be responsible and the command is safe to repeat, request one retry with sandbox_permissions=\"require_escalated\" and a short justification; the normal reviewer decides under auto and the user under ask. Omit any toolchain profile from the escape request. Do not replay unknown or partial effects. If the request is denied or the retry fails, stop and report it; an escape may not fix host PTY exhaustion or a restriction on the parent process.]"
	}
}

// ptyStartFailure reports the envelope that was planned without claiming the
// command or its sandbox wrapper actually started.
func ptyStartFailure(err error, sandboxed, requested, enforced bool) agentcore.AgentToolResult {
	result := errorResult(fmt.Sprintf("bash: could not start command: %v%s", err, ptyUnavailableHint(sandboxed, requested, enforced)))
	result.Details = map[string]any{"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": envelopeDetail(sandboxed)}
	return result
}

// bashYield clamps the caller's yield window, defaulting to bashDefaultYield.
func bashYield(ms int) time.Duration {
	if ms <= 0 {
		return bashDefaultYield
	}
	d := time.Duration(ms) * time.Millisecond
	if d < bashMinYield {
		return bashMinYield
	}
	if d > bashMaxYield {
		return bashMaxYield
	}
	return d
}

// Execute implements AgentTool. It streams combined stdout/stderr via onUpdate,
// waits up to the yield window for the command to finish, and hands back a
// bash_id when it is still running. Caller cancellation during that initial
// wait kills the command (the behavior Ctrl+C users expect); once Execute has
// returned a session, the process survives until write_stdin or exit.
// sandboxRetryKey marks a command that is already the retry after a path was
// re-admitted: the second run must not re-open the question that produced it.
type sandboxRetryKey struct{}

func withSandboxRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, sandboxRetryKey{}, true)
}

func sandboxRetryDone(ctx context.Context) bool {
	done, _ := ctx.Value(sandboxRetryKey{}).(bool)
	return done
}

// Execute runs one command: sandboxed by default, direct only where the gate
// granted a Direct decision. A sandbox denial that names a path is offered back
// to the person before the failure is returned (see OnSandboxDenied).
func (t *BashTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (result agentcore.AgentToolResult, execErr error) {
	actualEnvelope := "not_started"
	executionReason := ""
	defer func() {
		if executionReason != "" {
			details, _ := result.Details.(map[string]any)
			if details == nil {
				details = map[string]any{}
			}
			details["execution_reason"], details["execution_envelope"] = executionReason, actualEnvelope
			result.Details = details
		}
		if auth, ok := agentcore.AuthorizationFromContext(ctx); ok {
			details, _ := result.Details.(map[string]any)
			if details == nil {
				details = map[string]any{}
			}
			details["authorization"], details["execution_envelope"] = auth, actualEnvelope
			result.Details = details
			if auth.Reason != "approved" || auth.EscapeRequested {
				summary := fmt.Sprintf("[authorization: %s; mode=%s; source=%s; execution=%s]", auth.Reason, auth.Mode, auth.Source, actualEnvelope)
				result.Content = append(result.Content, agentcore.NewTextContent(summary))
				// The executor replaces content with err.Error() on process failure.
				// Preserve the same structured answer in that model-visible path.
				if execErr != nil {
					execErr = fmt.Errorf("%w\n%s", execErr, summary)
				}
			}
		}
	}()
	a, bad := decodeArgs[bashToolArgs](args, "bash")
	if bad != nil {
		return *bad, nil
	}
	if a.Command == "" {
		return errorResult("bash: command is required"), nil
	}
	var profileEnv []string
	if a.Profile != "" {
		grant, ok := agentcore.ToolchainGrantFromContext(ctx)
		if !ok || grant.Name != a.Profile {
			executionReason = "profile_not_authorized"
			return errorResult("bash: profile_not_authorized; command was not run"), nil
		}
		resolve := t.ResolveToolchain
		if resolve == nil {
			resolve = toolchain.Resolve
		}
		plan, err := resolve(ctx, t.Dir, a.Profile)
		if err != nil || plan.Binding != grant.Binding || plan.Executable != grant.Executable {
			executionReason = "profile_changed"
			return errorResult("bash: profile_changed; toolchain facts changed after authorization; command was not run"), nil
		}
		if t.Permissions == nil || t.Permissions.Mode() != permissions.FullAccess {
			if t.Sandbox == nil {
				executionReason = "profile_unavailable"
				return errorResult("bash: profile requires an available OS sandbox; command was not run"), nil
			}
			ctx = agentcore.WithSandboxRequest(ctx)
		}
		profileEnv = []string{"PATH=" + filepath.Dir(grant.Executable) + string(os.PathListSeparator) + os.Getenv("PATH"), "GOROOT=" + plan.GoRoot}
	} else if _, ok := agentcore.ToolchainGrantFromContext(ctx); ok {
		executionReason = "profile_changed"
		return errorResult("bash: profile_changed; the authorized profile is absent; command was not run"), nil
	}
	if binding := agentcore.ExecutionBindingFromContext(ctx); binding != "" {
		if err := judge.VerifyExecutionBinding(ctx, "bash", args, t.Dir, binding); err != nil {
			return errorResult("bash: " + err.Error()), nil
		}
	}
	if a.Network == "on" && (t.Permissions == nil || t.Permissions.Mode() != permissions.FullAccess) &&
		!agentcore.NetworkGrantedFromContext(ctx) && !agentcore.DirectGrantedFromContext(ctx) {
		return errorResult("bash: network access was requested but was not authorized; the command was not run. Ask for a network approval, or keep the command local"), nil
	}

	shell := resolveShell(t.Shell, runtime.GOOS, shellLookPath)
	argv, cleanup, msg, ok, sandboxed := t.sandboxArgv(ctx, shell, a.Command, a.SandboxPermissions, a.TTY)
	if !ok {
		if msg == "" {
			return errorResult("bash: command blocked"), nil
		}
		return errorResult(msg), nil
	}
	// The model asked for an envelope and the gate decided: it may have granted
	// the escape (bare) or re-contained the call. The person sees that decision
	// on the card and in the gate's note, but the model's context only ever
	// carries the result text — so the decision has to ride here too (see
	// escapeNote). Without it, a re-contained request is indistinguishable from
	// a granted one, and the model goes on reasoning about a sandbox it is not in.
	note := escapeNote(a.SandboxPermissions, sandboxed)

	var timeout time.Duration
	if a.TimeoutMs > 0 {
		timeout = time.Duration(a.TimeoutMs) * time.Millisecond
		if timeout > bashMaxTimeout {
			timeout = bashMaxTimeout
		}
	}
	yield := bashYield(a.YieldMs)

	// Stream output chunks while this call is in flight. The gate ensures a
	// chunk racing the end of the initial wait cannot call onUpdate after
	// Execute has returned.
	var obsMu sync.Mutex
	obsOpen := onUpdate != nil
	var observer func(string)
	if onUpdate != nil {
		observer = func(chunk string) {
			obsMu.Lock()
			defer obsMu.Unlock()
			if obsOpen {
				onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(chunk)}})
			}
		}
	}

	scope, ok := resourceguard.ScopeFromContext(ctx)
	if !ok {
		scope = resourceguard.NewScope(ctx, resourceguard.ScopeMain)
	}
	sess, err := t.manager().Start(execsess.StartRequest{
		Command:  a.Command,
		Argv:     argv,
		Dir:      t.Dir,
		Timeout:  timeout,
		Cleanup:  cleanup,
		Observer: observer,
		TTY:      a.TTY,
		Env:      profileEnv,
		Scope:    scope,
		Guard:    takeResourceGuard(ctx),
		Context:  ctx,
		Sandbox: execsess.SandboxInfo{
			Envelope:            envelopeDetail(sandboxed),
			EscalationRequested: strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated),
			Enforced:            t.ForceSandbox || t.InspectOnly,
			Profile:             a.Profile != "",
			AutoReview:          t.Permissions != nil && t.Permissions.Mode() == permissions.Auto,
		},
	})
	if err != nil {
		var guarded *execsess.GuardedLaunchError
		if errors.As(err, &guarded) {
			message := "bash: guarded launch did not execute the command; cleanup may be unconfirmed"
			if guarded.EffectUnknown {
				message = "bash: guarded launch state is unknown; inspect effects and do not automatically retry"
			}
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(message)},
				Details: map[string]any{"code": "cleanup_incomplete", "cleanup_known": false, "effect_unknown": guarded.EffectUnknown, "envelope": envelopeDetail(sandboxed)}, IsError: true}, nil
		}
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("")}},
				fmt.Errorf("bash: could not start shell %q: %v (cwd %q, argv %s). On Windows install Git for Windows (Git Bash) or configure BashTool.Shell; otherwise PowerShell/cmd are used", shell.path, execErr.Err, t.Dir, shellArgvPreview(argv))
		}
		if a.TTY && looksPTYUnavailable(err.Error()) {
			return ptyStartFailure(err, sandboxed, strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated), t.ForceSandbox || t.InspectOnly), nil
		}
		return errorResult(fmt.Sprintf("bash: could not start command: %v", err)), nil
	}
	actualEnvelope = envelopeDetail(sandboxed)

	exited := sess.Wait(ctx, yield, execsess.WaitExit)
	if onUpdate != nil {
		obsMu.Lock()
		obsOpen = false
		obsMu.Unlock()
		sess.SetObserver(nil)
	}

	// Caller cancellation during the initial wait stops the command, matching
	// the old foreground behavior (Ctrl+C kills the running command).
	if !exited && ctx.Err() != nil {
		sess.Kill()
		out := truncateBashOutput(normalizeShellOutput(sess.ReadNew()))
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(out)}},
			fmt.Errorf("bash: command canceled\n%s\n%s", out, shellTraceLine(shell, argv, t.Dir, -1))
	}

	snap := sess.Snapshot()
	out := truncateBashOutput(normalizeShellOutput(sess.ReadNew()))
	if exited {
		if resourceErr, resourceDetails := resourceExceeded(snap.Resource); resourceErr != nil {
			resourceDetails["envelope"] = envelopeDetail(sandboxed)
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(out)}, Details: resourceDetails}, resourceErr
		}
		if message, details := resourceCleanupIncomplete(snap.Resource); message != "" {
			details["envelope"] = envelopeDetail(sandboxed)
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(out + "\n[" + message + "]")}, Details: details, IsError: true}, nil
		}
	}
	// A failed sandboxed command is labelled so the model can tell sandbox
	// policy from an ordinary failure and, when warranted, ask for escalation.
	// The hint is appended to the output the model sees (the error line and the
	// result content), not to the user's view.
	hint := ""
	sandboxDenied := sandboxed && snap.ExitCode != 0 && looksSandboxDenied(out)
	// PTY failures receive a specific bounded, reviewed retry hint. A sandbox
	// escape is not guaranteed to fix a host-level PTY failure.
	ptyUnavailable := snap.ExitCode != 0 && looksPTYUnavailable(out)
	gitPushFailed := sandboxed && snap.ExitCode != 0 && judge.ContainsLiteralGitPush(a.Command)
	enforced := t.ForceSandbox || t.InspectOnly
	switch {
	case gitPushFailed && enforced:
		hint = sandboxEnforcedHint
	case gitPushFailed:
		if strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated) {
			hint = gitPushEscalationDeniedHint
		} else {
			hint = gitPushFailureHint
		}
	case ptyUnavailable:
		hint = ptyUnavailableHint(sandboxed, strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated), enforced)
	case sandboxDenied && enforced:
		hint = sandboxEnforcedHint + sandboxFalseNegativeNote
	case sandboxDenied:
		if strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated) {
			hint = sandboxEscalationDeniedHint
			// Auto mode may still have a bounded review available; the gate,
			// not the output text, determines whether it does.
			if t.Permissions != nil && t.Permissions.Mode() == permissions.Auto {
				hint += sandboxEscalationAutoNote
			}
		} else {
			hint = sandboxEscalationHint
		}
	}
	// A missing ripgrep is the one failure the search guidance cannot cover:
	// the grep/find tools are ripgrep-backed too, so the hint has to point at
	// the shell's own grep/find rather than at a tool that will fail next.
	// Checked after the sandbox hint so a genuine sandbox denial keeps its
	// escalation advice; the two markers do not overlap in practice (a missing
	// binary prints "command not found", not "operation not permitted").
	rgMissing := false
	if snap.ExitCode != 0 && !gitPushFailed && !ptyUnavailable && !sandboxDenied && looksRGMissing(out) {
		rgMissing = true
		hint = rgMissingHint
	}
	// A failure no other hint explains still leaves the model guessing which
	// envelope it got (a contained retry of an escape request fails exactly like
	// a granted one would).
	if hint == "" {
		hint = note
	}

	// The sandbox denied a path this command needs. Offer it back to the person
	// — the question is the refused-escape dialog's, asked at the moment the
	// failure makes it concrete — and on a yes run the command again with the
	// path admitted: the grant is in the table before the retry builds its
	// profile, so the second run happens INSIDE the sandbox. A refusal, or a
	// second denial, leaves the original failure in place. Escalation requests
	// are skipped: the escape flow already had its say about that path.
	denialPath := ""
	if sandboxDenied && !ptyUnavailable && a.Profile != "" {
		hint = "\n[toolchain profile: scoped permissions were retained inside the sandbox. No automatic retry or escape was performed. Inspect the denied access and request the missing capability in a new reviewed call; go-download additionally requests module-cache writes, while network=on is separate.]"
	}
	if sandboxDenied && hasResourceTicket(ctx) && !ptyUnavailable && !gitPushFailed && a.Profile == "" {
		hint = "\n[resourceguard: no automatic retry was performed; a new reviewed call requires a fresh resource reservation.]"
	}
	if sandboxDenied && !hasResourceTicket(ctx) && !ptyUnavailable && a.Profile == "" && !gitPushFailed && t.OnSandboxDenied != nil && !sandboxRetryDone(ctx) &&
		!strings.EqualFold(strings.TrimSpace(a.SandboxPermissions), sandboxPermissionEscalated) {
		// The denial's own message is the ground truth about which path was
		// refused: the OS prints the file the syscall failed on, read or write,
		// whatever the shell built it from. The command text only gets a say
		// when the message names nothing grantable.
		p := judge.PathsFromDenial(out, t.Dir)
		if p == "" {
			p = judge.GrantablePathFromText(a.Command, a.Justification, t.Dir)
		}
		denialPath = p
		if p != "" && t.deniedAsked.First(p) {
			switch t.OnSandboxDenied(ctx, p, a.Command) {
			case SandboxDenialReAdmitted:
				return t.Execute(withSandboxRetry(ctx), id, args, onUpdate)
			}
		}
	}
	if sandboxDenied && !ptyUnavailable && !gitPushFailed && denialPath == "" {
		// Every path the OS named was system-protected or credential material.
		// Offering a one-click path grant would be a lie: SIP will still refuse
		// /private/var/select/sh, and ~/.ssh/known_hosts is not something this
		// dialog may hand over. Say what the user can actually do.
		if why := judge.DenialExplanation(out, t.Dir); why != "" {
			hint += "\n[sandboxed: " + why + "]" + sandboxFalseNegativeNote
		}
	}

	if !exited {
		text := out
		if text != "" {
			text += "\n"
		}
		text += fmt.Sprintf("[%s: running]\nUse write_stdin with bash_id %q to read more output; send chars \"%s\" (Ctrl-C) to interrupt.",
			sess.ID, sess.ID, interruptHint)
		if message, _ := resourceCleanupIncomplete(snap.Resource); message != "" {
			text += "\n[" + message + "]"
		}
		text += note
		details := map[string]any{
			"bash_id": sess.ID, "status": string(execsess.StatusRunning),
			"execution_id": snap.ExecutionID, "cwd": snap.Dir, "tty": snap.TTY,
			"envelope": envelopeDetail(sandboxed),
		}
		if snap.Guarded {
			details["resource_guarded"] = true
		}
		return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(text)},
			Details: details,
		}, nil
	}

	if snap.TimedOut {
		return agentcore.AgentToolResult{
				Content: agentcore.ContentList{agentcore.NewTextContent(out + note)},
				Details: map[string]any{"envelope": envelopeDetail(sandboxed), "shell": shell.path, "cwd": t.Dir, execobserve.DetailKey: executionObservation(snap, sess.RetainedOutput())},
			},
			fmt.Errorf("bash: command timed out after %s\n%s\n%s", snap.Timeout, out, shellTraceLine(shell, argv, t.Dir, -1))
	}
	if snap.ExitCode != 0 {
		details := map[string]any{"exitCode": snap.ExitCode, "shell": shell.path, "cwd": t.Dir, execobserve.DetailKey: executionObservation(snap, sess.RetainedOutput())}
		details["envelope"] = envelopeDetail(sandboxed)
		if snap.Guarded {
			details["resource_guarded"] = true
		}
		if snap.Err != "" {
			details["processError"] = snap.Err
		}
		if sandboxDenied {
			details["sandboxDenied"] = true
		}
		if ptyUnavailable {
			details["ptyUnavailable"] = true
		}
		if rgMissing {
			details["rgMissing"] = true
		}
		description := "exited with " + processExitReason(snap)
		if snap.ExitCode < 0 && snap.Err != "" {
			description = "terminated: " + processExitReason(snap)
		}
		return agentcore.AgentToolResult{
				Content: agentcore.ContentList{agentcore.NewTextContent(out)},
				Details: details,
			},
			fmt.Errorf("bash: command %s\n%s%s\n%s", description, out, hint, shellTraceLine(shell, argv, t.Dir, snap.ExitCode))
	}
	observation := executionObservation(snap, sess.RetainedOutput())
	details := map[string]any{"exitCode": 0, "envelope": envelopeDetail(sandboxed), "shell": shell.path, execobserve.DetailKey: observation}
	if snap.Guarded {
		details["resource_guarded"] = true
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(out + note + successfulPermissionObservationNote(observation))},
		Details: details,
	}, nil
}

// envelopeDetail is the per-call marker the card and the transcript show: where
// the command actually ran. It is the fact the sandbox question turns on, so it
// rides every result rather than only the failures — a card that says nothing
// is a card whose reader has to guess.
func envelopeDetail(sandboxed bool) string {
	if sandboxed {
		return "sandbox"
	}
	return "bare"
}

// escapeNote is the line the model gets about the envelope it asked for. Empty
// for an ordinary call: the envelope only matters here when the model requested
// a different one.
//
// It exists because "the escape was approved" and "the command ran" are two
// different facts, and under auto the gate can allow a call while re-containing
// it (judge's ConsentGate: only an explicit Direct decision runs bare, anything
// less keeps the sandbox). The person sees that decision — the card's
// envelope marker and the gate's note — but the model's context carries only the
// result text, so without this line a contained retry reads exactly like a
// granted escape. The model then reasons about a sandbox it is not in, and the
// next thing it does is blame the sandbox for a tool's own behavior.
func escapeNote(perms string, sandboxed bool) string {
	if !strings.EqualFold(strings.TrimSpace(perms), sandboxPermissionEscalated) {
		return ""
	}
	if sandboxed {
		return "\n[escape not granted: this call ran inside the sandbox; inspect its completed outcome " +
			"before considering any further reviewed request]"
	}
	return "\n[escape granted: this call ran outside the sandbox]"
}
