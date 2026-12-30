// Package toolworker runs file tools in a fresh, per-call OS sandbox. The
// process running the agent is never sandboxed: credentials, model connections,
// history and the rewind journal stay in the parent. Only approved tool input,
// the workspace and the grant snapshot cross the process boundary.
package toolworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/patch"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/proc"
	"github.com/getan/golder/internal/seatbelt"
)

const Flag = "--tool-worker"

// Request carries one approved call. No credential or persistent state path is
// transferred; the worker never opens grants.json. Exact grants are copied from
// the call context after the boundary gate has answered.
type Request struct {
	Name        string          `json:"name"`
	ID          string          `json:"id"`
	Args        json.RawMessage `json:"args"`
	Root        string          `json:"root"`
	ExtraRoots  []string        `json:"extraRoots,omitempty"`
	Grants      grants.Entries  `json:"-"`
	Rows        []grantWire     `json:"grants"`
	ReadFile    string          `json:"readFile,omitempty"`
	WriteFile   string          `json:"writeFile,omitempty"`
	ProjectOnly bool            `json:"projectOnly,omitempty"`
}

// grantWire is only for this one-call IPC, not the on-disk grants schema.
// Grant.Allow/Deny are tagged json:"-" intentionally (disk rows use letter
// strings); sending Entries directly would silently drop BOTH capability bits
// and turn every worker grant into an undecided row.
type grantWire struct {
	Path     string            `json:"path"`
	Allow    grants.Capability `json:"allow"`
	Deny     grants.Capability `json:"deny"`
	Scope    grants.Scope      `json:"scope"`
	Lifetime grants.Lifetime   `json:"lifetime"`
	Source   string            `json:"source,omitempty"`
}

func grantRows(entries grants.Entries) []grantWire {
	var out []grantWire
	for _, g := range entries.All() {
		out = append(out, grantWire{g.Path, g.Allow, g.Deny, g.Scope, g.Lifetime, g.Source})
	}
	return out
}

func restoreGrantRows(rows []grantWire) grants.Entries {
	var out grants.Entries
	for _, r := range rows {
		g := grants.Grant{Path: r.Path, Allow: r.Allow, Deny: r.Deny, Scope: r.Scope, Lifetime: r.Lifetime, Source: r.Source}
		if r.Lifetime == grants.Remembered {
			out.Remembered = append(out.Remembered, g)
		} else {
			out.Session = append(out.Session, g)
		}
	}
	return out
}

type frame struct {
	Kind      string                       `json:"kind"`
	Result    agentcore.AgentToolResult    `json:"result,omitempty"`
	Snapshots []agenttool.SnapshotTransfer `json:"snapshots,omitempty"`
	Error     string                       `json:"error,omitempty"`
}

// Tool decorates a built-in file tool without changing its public schema,
// scheduling mode or identity. Only builtin file tools are decorated; shell,
// network, session and in-memory tools use their own execution routes.
type Tool struct {
	Original   agentcore.AgentTool
	Root       string
	ExtraRoots []string
	Snap       *agenttool.FileSnapshotRecorder
	Runner     seatbelt.CallRunner
	Mode       *permissions.State
	// RequireIsolation, when set, refuses a call whose OS runner is missing
	// instead of running the native tool in-process. Production sets it where
	// isolation is the default; on a platform with no sandbox implementation it
	// stays false so the tools keep working as they always did.
	RequireIsolation bool
	// Binary overrides the current executable (integration tests only).
	Binary string
	// timeout and exitGrace are test hooks. Production leaves them zero and
	// uses the per-tool defaults below.
	timeout   time.Duration
	exitGrace time.Duration
}

const (
	defaultReadTimeout     = 30 * time.Second
	defaultSearchTimeout   = 120 * time.Second
	defaultImageTimeout    = 60 * time.Second
	defaultPatchTimeout    = 120 * time.Second
	defaultWorkerExitGrace = 2 * time.Second
	workerReapTimeout      = 2 * time.Second
)

func workerTimeoutFor(name string) time.Duration {
	switch name {
	case "read", "ls":
		return defaultReadTimeout
	case "grep", "find":
		return defaultSearchTimeout
	case "view_image":
		return defaultImageTimeout
	case "apply_patch", "write":
		return defaultPatchTimeout
	default:
		return defaultSearchTimeout
	}
}

func (t *Tool) workerTimeout() time.Duration {
	if t.timeout > 0 {
		return t.timeout
	}
	return workerTimeoutFor(t.Name())
}

func (t *Tool) workerExitGrace() time.Duration {
	if t.exitGrace > 0 {
		return t.exitGrace
	}
	return defaultWorkerExitGrace
}

func traceToolWorker(tool, callID, phase string, started time.Time, pid int, result bool, cancelReason string, exitCode int) {
	if !diagtrace.Enabled() {
		return
	}
	diagtrace.Event("toolworker",
		"tool_worker_%s tool=%s call_id=%s pid=%d elapsed_ms=%d result_received=%t exit_code=%d cancel_reason=%s",
		phase, briefTrace(tool, 60), briefTrace(callID, 80), pid,
		time.Since(started).Milliseconds(), result, exitCode, briefTrace(cancelReason, 40))
}

func briefTrace(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if r < 32 || r == 127 {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= limit {
			break
		}
	}
	return b.String()
}

type workerWaitResult struct {
	err          error
	canceled     bool
	exitTimedOut bool
	cancelReason string
}

func waitWorkerProcess(ctx context.Context, cmd *exec.Cmd, grace time.Duration) workerWaitResult {
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-waitCh:
		return workerWaitResult{err: err}
	case <-ctx.Done():
		killWorkerProcess(cmd)
		err, reaped := awaitReaped(waitCh)
		reason := "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		if !reaped {
			return workerWaitResult{err: errors.New("worker process did not exit after kill"), canceled: true, cancelReason: reason + "_kill_failed"}
		}
		return workerWaitResult{err: err, canceled: true, cancelReason: reason}
	case <-timer.C:
		killWorkerProcess(cmd)
		err, reaped := awaitReaped(waitCh)
		if !reaped {
			return workerWaitResult{err: errors.New("worker process did not exit after exit-grace kill"), exitTimedOut: true, cancelReason: "exit_grace_kill_failed"}
		}
		return workerWaitResult{err: err, exitTimedOut: true, cancelReason: "exit_grace"}
	}
}

func awaitReaped(waitCh <-chan error) (error, bool) {
	timer := time.NewTimer(workerReapTimeout)
	defer timer.Stop()
	select {
	case err := <-waitCh:
		return err, true
	case <-timer.C:
		return nil, false
	}
}

func workerExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

func (t *Tool) Name() string                               { return t.Original.Name() }
func (t *Tool) Description() string                        { return t.Original.Description() }
func (t *Tool) Schema() json.RawMessage                    { return t.Original.Schema() }
func (t *Tool) ExecutionMode() agentcore.ToolExecutionMode { return t.Original.ExecutionMode() }

func (t *Tool) Execute(ctx context.Context, id string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if t.Mode != nil && t.Mode.Mode() == permissions.FullAccess {
		res, err := t.Original.Execute(ctx, id, args, nil)
		return withEnvelope(res, false), err
	}
	if agentcore.DirectGrantedFromContext(ctx) && !agentcore.SandboxRequestedFromContext(ctx) {
		// A gate (not the tool arguments) explicitly approved running this
		// one call without the OS runner. The native tool's own path policy and
		// one-call read/write grants still apply.
		res, err := t.Original.Execute(ctx, id, args, nil)
		return withEnvelope(res, false), err
	}
	if t.Name() == "apply_patch" && t.Snap == nil {
		return failed("no rewind recorder for isolated patch; refusing to write")
	}
	if t.Runner == nil {
		if t.RequireIsolation {
			return failed("no OS sandbox for this file tool; refusing to run outside the sandbox")
		}
		res, err := t.Original.Execute(ctx, id, args, nil)
		return withEnvelope(res, false), err
	}
	bin := t.Binary
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil {
			return failed("cannot find tool worker executable: " + err.Error())
		}
	}
	req := Request{Name: t.Name(), ID: id, Args: args, Root: t.Root, ExtraRoots: t.ExtraRoots,
		ReadFile: agentcore.ReadGrantFromContext(ctx), WriteFile: agentcore.WriteGrantFromContext(ctx)}
	if s := grants.Process(); s != nil {
		req.Grants = s.Entries()
		req.Rows = grantRows(req.Grants)
	}
	if agenttool.ProjectOnly(ctx) {
		req.ProjectOnly = true
		req.ExtraRoots, req.Rows, req.Grants = nil, nil, grants.Entries{}
		req.ReadFile, req.WriteFile = "", ""
	}
	policy, perr := workerPolicy(req, req.ExtraRoots, bin)
	if perr != nil {
		return failed(perr.Error())
	}
	if t.Name() == "apply_patch" {
		// Patches may edit advertised skills, while reads cannot write there.
		policy.WriteDirs = append(policy.WriteDirs, safePaths(req.ExtraRoots)...)
	} else {
		// The read tools cannot write. Do not give an in-process bug or a
		// compromised rg subprocess write access merely because the user granted
		// that directory for a DIFFERENT tool.
		policy.WriteDirs, policy.WriteFiles = nil, nil
		policy.ReadOnlyFilesystem = true
	}
	seatbelt.RefusedPaths(&policy)
	workerStart := time.Now()
	workerCtx, cancelWorker := context.WithTimeout(ctx, t.workerTimeout())
	defer cancelWorker()
	toolName, callID := t.Name(), briefTrace(id, 80)
	traceToolWorker(toolName, callID, "started", workerStart, 0, false, "", 0)
	argv, cleanup, err := t.Runner.SandboxCall([]string{bin, Flag}, t.Root, policy)
	if err != nil {
		traceToolWorker(toolName, callID, "failed", workerStart, 0, false, "sandbox", -1)
		return failed("cannot create tool sandbox: " + err.Error())
	}
	if cleanup != nil {
		defer cleanup()
	}
	// apply_patch/view_image also take a class lane (single write / single image);
	// every worker consumes the same global pool. bash and sub-agents never enter
	// this path.
	release, err := acquireWorkerSlot(workerCtx, t.Name())
	if err != nil {
		if ctx.Err() == nil && errors.Is(workerCtx.Err(), context.DeadlineExceeded) {
			traceToolWorker(toolName, callID, "timeout", workerStart, 0, false, "slot", -1)
			return failed(fmt.Sprintf("tool worker timed out after %s waiting for a worker slot (%s)", t.workerTimeout(), toolName))
		}
		traceToolWorker(toolName, callID, "timeout", workerStart, 0, false, "cancelled", -1)
		return failed(err.Error())
	}
	defer release()
	cmd := proc.CommandContext(workerCtx, argv[0], argv[1:]...)
	configureWorkerProcess(cmd)
	cmd.Dir = t.Root
	cmd.Env = workerEnv()
	cmd.WaitDelay = t.workerExitGrace()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return failed("tool worker stdin: " + err.Error())
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return failed("tool worker stdout: " + err.Error())
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		return failed("cannot start tool worker: " + err.Error())
	}
	// exec.CommandContext only calls Cancel after Wait starts consuming the
	// context result. Decode may be blocked before Wait, so terminate the
	// process group immediately when the worker deadline or caller cancels.
	stopContextKill := context.AfterFunc(workerCtx, func() { killWorkerProcess(cmd) })
	defer stopContextKill()
	pid := cmd.Process.Pid
	traceToolWorker(toolName, callID, "started", workerStart, pid, false, "", 0)
	enc := json.NewEncoder(stdin)
	dec := json.NewDecoder(bufio.NewReader(stdout))
	if err = enc.Encode(req); err != nil {
		_ = stdin.Close()
		wait := waitWorkerProcess(workerCtx, cmd, t.workerExitGrace())
		traceToolWorker(toolName, callID, "exited", workerStart, pid, false, wait.cancelReason, workerExitCode(wait.err))
		return failed("cannot send tool call: " + err.Error())
	}
	traceToolWorker(toolName, callID, "request_sent", workerStart, pid, false, "", 0)
	var outcome agentcore.AgentToolResult
	var haveResult bool
	for {
		var f frame
		if err = dec.Decode(&f); err != nil {
			break
		}
		switch f.Kind {
		case "baseline":
			traceToolWorker(toolName, callID, "baseline_received", workerStart, pid, haveResult, "", 0)
			// ACK *before* the worker writes anything. If it dies during the
			// write, /rewind still knows the previous content.
			t.Snap.ImportWorkerBaseline(f.Snapshots)
			if err = enc.Encode(frame{Kind: "ack"}); err != nil {
				break
			}
		case "result":
			outcome, haveResult = f.Result, true
			traceToolWorker(toolName, callID, "result_received", workerStart, pid, true, "", 0)
		case "error":
			err = errors.New(f.Error)
			traceToolWorker(toolName, callID, "result_received", workerStart, pid, true, "worker_error", 0)
		}
		if err != nil || haveResult {
			break
		}
	}
	_ = stdin.Close()
	traceToolWorker(toolName, callID, "wait_started", workerStart, pid, haveResult, "", 0)
	wait := waitWorkerProcess(workerCtx, cmd, t.workerExitGrace())
	if wait.exitTimedOut {
		traceToolWorker(toolName, callID, "exit_timeout", workerStart, pid, haveResult, wait.cancelReason, workerExitCode(wait.err))
	}
	phase := "exited"
	traceToolWorker(toolName, callID, phase, workerStart, pid, haveResult, wait.cancelReason, workerExitCode(wait.err))
	if wait.canceled {
		if ctx.Err() != nil {
			return failed("tool worker cancelled: " + ctx.Err().Error())
		}
		traceToolWorker(toolName, callID, "timeout", workerStart, pid, haveResult, wait.cancelReason, workerExitCode(wait.err))
		if haveResult {
			return failed(fmt.Sprintf("tool worker timed out after %s while exiting (%s); result discarded", t.workerTimeout(), toolName))
		}
		if t.Name() == "apply_patch" {
			return failed(fmt.Sprintf("tool worker timed out after %s (%s); the patch may be partially applied — inspect files before retrying", t.workerTimeout(), toolName))
		}
		return failed(fmt.Sprintf("tool worker timed out after %s (%s)", t.workerTimeout(), toolName))
	}
	if wait.exitTimedOut && haveResult && err == nil {
		if t.Name() == "apply_patch" {
			return failed(fmt.Sprintf("tool worker returned a result but did not exit (%s); patch outcome is uncertain — inspect files before retrying", toolName))
		}
		// The complete read-only result crossed the IPC boundary; recover the
		// call without waiting forever for a child stuck in libc exit.
		return withEnvelope(outcome, true), nil
	}
	if haveResult && wait.err == nil && err == nil {
		return withEnvelope(outcome, true), nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = wait.err
	}
	if err == nil {
		err = errors.New("worker returned no result")
	}
	return failed("tool worker failed: " + err.Error() + workerStderr(stderr.String()))
}

// workerPolicy builds the mount set for one worker call. Ambient grants (the
// session table) and configured extra roots are filtered: a grant for a
// protected path must not become a worker mount, and — the bug this fixes — it
// must not fail an unrelated call either. One session read grant for ~/.ssh
// used to make every later tool call fail with "grant targets protected state
// or credential material", because the check rejected the whole request
// instead of dropping the one path.
//
// The one-call read/write grants are different: the caller asked for that exact
// path on this call, so a protected target is a real refusal, not ambient noise.
func workerPolicy(req Request, extraRoots []string, bin string) (seatbelt.CallPolicy, error) {
	policy := seatbelt.CallPolicy{ReadDirs: safePaths(extraRoots), ReadFiles: []string{bin}}
	for _, g := range req.Grants.All() {
		if g.Allow == 0 {
			continue
		}
		if !safeWorkerPath(g.Path) {
			continue
		}
		// The worker gets only effective grants, including exact "this read"
		// grants recorded in an earlier call. The whole table travels as well,
		// so a later exact refusal still overrides an ancestor at the tool level.
		if g.Allow.Has(grants.Read) && grants.Allows(g.Path, grants.Read) {
			if g.Scope == grants.Subtree {
				policy.ReadDirs = append(policy.ReadDirs, g.Path)
			} else {
				mountGrant(&policy.ReadDirs, &policy.ReadFiles, g.Path)
			}
		}
		if g.Allow.Has(grants.Write) && grants.Allows(g.Path, grants.Write) {
			if g.Scope == grants.Subtree {
				policy.WriteDirs = append(policy.WriteDirs, g.Path)
			} else {
				mountGrant(&policy.WriteDirs, &policy.WriteFiles, g.Path)
			}
		}
	}
	if req.ReadFile != "" {
		if !safeWorkerPath(req.ReadFile) {
			return seatbelt.CallPolicy{}, fmt.Errorf("tool worker grant targets protected state or credential material")
		}
		mountGrant(&policy.ReadDirs, &policy.ReadFiles, req.ReadFile)
	}
	if req.WriteFile != "" {
		if !safeWorkerPath(req.WriteFile) {
			return seatbelt.CallPolicy{}, fmt.Errorf("tool worker grant targets protected state or credential material")
		}
		mountGrant(&policy.WriteDirs, &policy.WriteFiles, req.WriteFile)
	}
	return policy, nil
}

// mountGrant routes one granted path by what it actually is. A directory needs
// a subtree rule — its children are the point of the grant — while a file needs
// a literal. An exact one-call grant on a directory used to land in ReadFiles,
// so the tool-level InsideResolved check passed while the OS profile denied
// every child; that is the same class of bug as the one-call write grant.
func mountGrant(dirs, files *[]string, p string) {
	if info, err := os.Stat(p); err == nil && info.IsDir() {
		*dirs = append(*dirs, p)
		return
	}
	*files = append(*files, p)
}

// safeWorkerPath reports whether p may be mounted into the worker. Protected
// state and credential material may never cross that boundary.
func safeWorkerPath(p string) bool {
	_, bad := judge.SecretPathReason(p)
	return !bad
}

// safePaths drops every path a worker must not mount.
func safePaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if safeWorkerPath(p) {
			out = append(out, p)
		}
	}
	return out
}

func failed(why string) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(why)}}, errors.New(why)
}

// withEnvelope records where the call actually ran: inside the worker's
// per-call OS sandbox, or in-process because the mode, a gate grant, or a
// missing runner took the native route. The card and the transcript read this
// one key; a call that failed before choosing a route gets nothing rather than
// a guess.
func withEnvelope(res agentcore.AgentToolResult, sandboxed bool) agentcore.AgentToolResult {
	if sandboxed {
		res = withSandboxRecoveryHint(res)
	}
	value := "bare"
	if sandboxed {
		value = "sandbox"
	}
	switch details := res.Details.(type) {
	case map[string]any:
		details["envelope"] = value
		res.Details = details
	case nil:
		res.Details = map[string]any{"envelope": value}
	}
	return res
}

// sandboxRecoveryHint is the native-tool path out of a denial. The bash-only
// sandbox_permissions field is not part of a file tool's schema: what a file
// tool needs is a readable root, not a process escape.
const sandboxRecoveryHint = "\n[sandboxed: this path is outside the sandbox's readable roots. Grant the directory with /boundary readable add <dir> (or GOLDER_READABLE_ROOTS=<dir>), then retry. sandbox_permissions is a bash-only field and is not accepted by file tools.]"

func withSandboxRecoveryHint(res agentcore.AgentToolResult) agentcore.AgentToolResult {
	if !judge.LooksSandboxDenied(agentcore.ContentToText(res.Content)) {
		return res
	}
	res.Content = append(res.Content, agentcore.NewTextContent(sandboxRecoveryHint))
	return res
}

func workerStderr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

// The model-facing tool receives the user's environment; the file worker does
// not. In particular API keys and proxy credentials must not cross into a
// process that can execute an untrusted binary (rg) under a shared UID.
func workerEnv() []string {
	var out []string
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "SYSTEMROOT", "WINDIR"} {
		if v, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+v)
		}
	}
	// The sandbox needs the state root so it can reassert its deny rule;
	// it does not make the directory readable in the worker.
	if h := os.Getenv("GOLDER_HOME"); h != "" {
		out = append(out, "GOLDER_HOME="+h)
	}
	return out
}

// Serve runs in the worker subprocess, exclusively. It consumes one request,
// creates a grant table in memory, executes a known file tool, then exits. The
// parent already passed the call through its three gates; these checks are a
// second layer, not a substitute for the parent gate or the OS sandbox.
func Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	dec := json.NewDecoder(in)
	enc := json.NewEncoder(out)
	var req Request
	if err := dec.Decode(&req); err != nil {
		return fmt.Errorf("tool worker request: %w", err)
	}
	if !filepath.IsAbs(req.Root) {
		return fmt.Errorf("tool worker: workspace root must be absolute")
	}
	if req.ProjectOnly {
		ctx = agenttool.WithProjectOnly(ctx)
	}
	s, err := grants.FromSnapshot(restoreGrantRows(req.Rows))
	if err != nil {
		return err
	}
	grants.SetProcess(s)
	defer grants.SetProcess(nil)
	if req.ReadFile != "" {
		ctx = agentcore.WithReadGrant(ctx, req.ReadFile)
	}
	if req.WriteFile != "" {
		ctx = agentcore.WithWriteGrant(ctx, req.WriteFile)
	}
	var tool agentcore.AgentTool
	switch req.Name {
	case "read":
		tool = &agenttool.ReadTool{Root: req.Root, ExtraRoots: req.ExtraRoots}
	case "view_image":
		tool = &agenttool.ViewImageTool{Root: req.Root, ExtraRoots: req.ExtraRoots}
	case "grep":
		tool = &agenttool.GrepTool{Root: req.Root}
	case "find":
		tool = &agenttool.FindTool{Root: req.Root}
	case "ls":
		tool = &agenttool.LsTool{Root: req.Root}
	case "apply_patch":
		snap := agenttool.NewFileSnapshotRecorder()
		p := &agenttool.ApplyPatchTool{Root: req.Root, ExtraRoots: req.ExtraRoots, Snap: snap,
			WritableAt: func(path string) bool { return grants.Allows(path, grants.Write) }}
		p.BeforePersist = func(changes []patch.Change) error {
			for _, ch := range changes {
				if ch.OldPath != "" {
					snap.Record(ch.OldPath)
				}
				snap.Record(ch.Path)
			}
			if err := enc.Encode(frame{Kind: "baseline", Snapshots: snap.PendingForWorker()}); err != nil {
				return err
			}
			var ack frame
			if err := dec.Decode(&ack); err != nil {
				return err
			}
			if ack.Kind != "ack" {
				return errors.New("parent did not acknowledge rewind baseline")
			}
			return nil
		}
		tool = p
	default:
		return fmt.Errorf("tool worker: unsupported tool %q", req.Name)
	}
	res, err := tool.Execute(ctx, req.ID, req.Args, nil)
	if err != nil {
		return enc.Encode(frame{Kind: "error", Error: err.Error()})
	}
	return enc.Encode(frame{Kind: "result", Result: res})
}
