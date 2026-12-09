package agenttool

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/getan/golder/internal/browserbinding"
	"github.com/getan/golder/internal/browsercontinuation"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/panecontrol"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/tuiosctl"
)

// ControlGuard is session-local authority, shared only by the three broker
// tools in one registry. Repository metadata and pane titles cannot grant it.
type ControlGuard struct {
	Root   string
	Mode   *permissions.State
	Runner seatbelt.CallRunner
	// Managed agents keep shell helpers read-only so only their patch tools
	// can write under a repository lease. Task-owned brokers additionally
	// restrict control and teardown to resources created by the attempt.
	InspectOnly    bool
	TaskOwned      bool
	browserSession string
	browserBinding *browserbinding.Binding
	continuations  *browsercontinuation.Coordinator
	// BrowserProxy resolves the person's explicit browser route at launch time.
	// It is wired by the CLI assembly layer; nil keeps library/tests direct.
	BrowserProxy     func() (string, error)
	mu               sync.Mutex
	launchMu         sync.Mutex
	panes            map[string]controlledPane
	externalPanes    map[string]externalPaneLease
	browsers         map[string]controlledBrowser
	browserTakeovers map[string]browserTakeover
	browserProfiles  map[string]bool // explicit operator consent, this agent only
	id               string
	leaseStore       *panecontrol.Store
	agentIdentity    panecontrol.Agent
	leaseStop        chan struct{}
	leaseDone        chan struct{}
	extensionState   *seatbelt.ExtensionState // operator-only offline auth viewer
}

type controlledPane struct {
	cwd              string
	network          bool
	isolated         bool
	browser          bool
	browserRuntime   bool
	sealed           bool
	policy           [32]byte
	cleanup          func()
	closeUnconfirmed bool
}

type controlledBrowser struct {
	socket         string
	window         string
	profile        string
	proxyMode      string
	isolated       bool
	browserRuntime bool
	policy         [32]byte
}

func NewControlGuard(root string) *ControlGuard {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic("control identity: " + err.Error())
	}
	return &ControlGuard{Root: root, Mode: permissions.New(permissions.Auto), Runner: seatbelt.New(root),
		panes: map[string]controlledPane{}, externalPanes: map[string]externalPaneLease{},
		browsers: map[string]controlledBrowser{}, browserTakeovers: map[string]browserTakeover{},
		id: hex.EncodeToString(id[:])}
}

func (g *ControlGuard) full() bool {
	return g != nil && !g.InspectOnly && g.Mode != nil && g.Mode.Mode() == permissions.FullAccess
}

func (g *ControlGuard) network(ctx context.Context) bool {
	return g.full() || agentcore.NetworkGrantedFromContext(ctx)
}

func (g *ControlGuard) host(ctx context.Context, requested bool) bool {
	if g.InspectOnly || agentcore.SandboxRequestedFromContext(ctx) || seatbelt.ModeFromEnv() == seatbelt.ModeEnforce {
		return false
	}
	return g.full() || (requested && agentcore.HostControlGrantedFromContext(ctx))
}

func (g *ControlGuard) pane(id string) (controlledPane, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.panes[id]
	return p, ok
}

func (g *ControlGuard) checkPane(ctx context.Context, win tuiosctl.Window, own string, host, input bool) error {
	o := tuiosctl.FromEnv()
	return g.checkPaneAtLease(ctx, win, own, o.Session, o.Socket, host, input, false)
}

func (g *ControlGuard) checkPaneAt(ctx context.Context, win tuiosctl.Window, own, session, socket string, host, input bool) error {
	return g.checkPaneAtLease(ctx, win, own, session, socket, host, input, false)
}

func (g *ControlGuard) checkPaneAtLease(ctx context.Context, win tuiosctl.Window, own, session, socket string, host, input, consumeLease bool) error {
	if sensitivePane(win) {
		g.revokeExternal(win.WindowID)
		return errors.New("authorization panes are operator-only; agent control is refused")
	}
	if win.WindowID == own && input {
		return errors.New("refusing agent input into its own pane or approval UI")
	}
	if input && paneIsAgent(win) {
		g.revokeExternal(win.WindowID)
		return errors.New("refusing input into an agent/approval pane; only the person may answer approvals")
	}
	p, managed := g.pane(win.WindowID)
	if g.InspectOnly && !managed {
		return errors.New("managed agents can control only panes they created")
	}
	if input && g.paneIsBrowser(win) {
		g.revokeExternal(win.WindowID)
		return errors.New("use the browser tool for browser panes; terminal input could bypass browser action review")
	}
	managedEnvelope := managed && (p.isolated || g.full() ||
		p.browserRuntime && !agentcore.SandboxRequestedFromContext(ctx) && seatbelt.ModeFromEnv() != seatbelt.ModeEnforce)
	if !managedEnvelope {
		leased, leaseErr := g.checkExternalLease(win, session, socket, input, false)
		if leaseErr != nil {
			return leaseErr
		}
		if leased {
			if agentcore.SandboxRequestedFromContext(ctx) || seatbelt.ModeFromEnv() == seatbelt.ModeEnforce {
				return errors.New("an operator-claimed pane cannot satisfy required local OS containment")
			}
			if input && tuiosRemoteHint(win) && !g.network(ctx) {
				return errors.New("SSH pane input requires reviewed network authority")
			}
			if consumeLease {
				stillLeased, err := g.checkExternalLease(win, session, socket, input, true)
				if err != nil {
					return err
				}
				if !stillLeased {
					return errors.New("pane write-control lease changed before the operation; nothing was sent")
				}
			}
			return nil
		}
		if !g.host(ctx, host) {
			return errors.New("pane is not controlled by this agent; use tuios claim with scope=session for reusable operator consent, or host_control:true for this call only")
		}
		if input && !g.network(ctx) {
			return errors.New("external pane input requires reviewed network/host authority")
		}
		return nil
	}
	if input && (p.sealed || p.policy != controlPolicyStamp()) {
		return errors.New("pane permissions changed or its one-call grant has ended; create a new controlled pane")
	}
	if input && p.network && !g.network(ctx) {
		return errors.New("this pane has network access; request network:on for this input call")
	}
	if agentcore.SandboxRequestedFromContext(ctx) && !p.isolated {
		return errors.New("the target pane cannot satisfy the required sandbox")
	}
	return nil
}

func (g *ControlGuard) checkBrowser(ctx context.Context, id, socket string, host bool) error {
	g.mu.Lock()
	want, ok := g.browsers[id]
	g.mu.Unlock()
	required := agentcore.SandboxRequestedFromContext(ctx) || seatbelt.ModeFromEnv() == seatbelt.ModeEnforce
	details := browserEnvelopeFacts(want, ok, socket)
	details["sandbox_required"] = required
	details["sandbox_requested"] = agentcore.SandboxRequestedFromContext(ctx)
	details["sandbox_enforced"] = seatbelt.ModeFromEnv() == seatbelt.ModeEnforce
	details["execution_state"] = "not_dispatched"
	fail := func(code, message string) error {
		data, _ := json.Marshal(details)
		return &browserctl.Error{Code: code, Message: message, ExecutionState: "not_dispatched", Details: data}
	}
	if ok {
		if want.socket != canonicalBrowserSocket(socket) {
			return fail("browser_socket_mismatch", "browser identity is recorded, but its socket does not match; no input was sent")
		}
		if want.policy != controlPolicyStamp() {
			return fail("browser_policy_changed", "browser sandbox policy changed; open a new controlled browser")
		}
		if required && !want.isolated {
			return fail("browser_outer_sandbox_unavailable", "this owned browser cannot satisfy required outer OS containment; host_control is not a remedy")
		}
		if want.isolated || want.browserRuntime || g.full() {
			return nil
		}
		return fail("browser_outer_sandbox_unavailable", "the recorded browser has no valid controlled execution envelope; no input was sent")
	}
	if required {
		return fail("browser_outer_sandbox_unavailable", "an external browser cannot satisfy required outer OS containment; host_control is not a remedy")
	}
	if !g.host(ctx, host) {
		return fail("browser_not_owned", "browser is not owned by this agent; host_control:true requires a separate one-call authorization")
	}
	return nil
}

func browserEnvelopeFacts(owned controlledBrowser, found bool, socket string) map[string]any {
	backend := "external"
	if found {
		backend = "unconfined"
		if owned.isolated {
			backend = "outer_os_sandbox"
		} else if owned.browserRuntime {
			backend = "browser_runtime"
		}
	}
	return map[string]any{"ownership_record_found": found, "socket_matches": found && owned.socket == canonicalBrowserSocket(socket),
		"policy_matches": found && owned.policy == controlPolicyStamp(), "backend_envelope": backend}
}

// ownsBrowser is stricter than host_control or full access: it requires a
// recorded browser identity and endpoint, as well as the current policy.
func (g *ControlGuard) ownsBrowser(ctx context.Context, id, socket string) bool {
	g.mu.Lock()
	owned, ok := g.browsers[id]
	g.mu.Unlock()
	return ok && owned.socket == canonicalBrowserSocket(socket) && g.checkBrowser(ctx, id, socket, false) == nil
}

func (g *ControlGuard) rememberBrowser(id, socket, window, profile, proxyMode string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.panes[window]
	g.browsers[id] = controlledBrowser{socket: canonicalBrowserSocket(socket), window: window, profile: profile, proxyMode: proxyMode, isolated: p.isolated, browserRuntime: p.browserRuntime, policy: p.policy}
}

// A successfully launched native host has no tuios pane from which to inherit
// its envelope. Record its exact endpoint under the browser-only runtime
// ceiling; explicit sandbox requests still fail closed in checkBrowser.
func (g *ControlGuard) rememberNativeBrowser(id, socket, profile, proxyMode string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.browsers[id] = controlledBrowser{socket: canonicalBrowserSocket(socket), profile: profile, proxyMode: proxyMode, browserRuntime: true, policy: controlPolicyStamp()}
}

func (g *ControlGuard) release(id string) {
	g.mu.Lock()
	p, ok := g.panes[id]
	delete(g.panes, id)
	delete(g.externalPanes, id)
	delete(g.browserTakeovers, id)
	for bid, browser := range g.browsers {
		if browser.window == id {
			delete(g.browsers, bid)
		}
	}
	g.mu.Unlock()
	g.revokeExternalWith(id, true)
	if ok && p.cleanup != nil {
		p.cleanup()
	}
}

// launchArgv prepares a GUI terminal launch. It uses the real OS envelope
// wherever one exists and never silently falls back to bare execution there.
// On Windows, which has no OS sandbox implementation, the GUI terminal is the
// one exception: it runs unconfined and PrepareGUITerminal supplies an explicit
// environment allow list. tuios panes still fail closed.
func (g *ControlGuard) launchArgv(ctx context.Context, argv []string, cwd string, network bool, runtimeFiles ...string) ([]string, func(), bool, error) {
	return g.launchArgvForPlatform(ctx, argv, cwd, network, false, true, runtimeFiles...)
}

func (g *ControlGuard) launchArgvFor(ctx context.Context, argv []string, cwd string, network, browser bool, runtimeFiles ...string) ([]string, func(), bool, error) {
	return g.launchArgvForPlatform(ctx, argv, cwd, network, browser, false, runtimeFiles...)
}

// launchArgvForPlatform builds the pane launch. gui is true only for the
// in-process GUI terminal, whose process launcher accepts an explicit
// environment; tuios panes still fail closed when no OS sandbox exists.
func (g *ControlGuard) launchArgvForPlatform(ctx context.Context, argv []string, cwd string, network, browser, gui bool, runtimeFiles ...string) ([]string, func(), bool, error) {
	if g.Mode != nil && g.Mode.Mode() == permissions.ReadOnly {
		return nil, nil, false, errors.New("read-only mode cannot launch panes")
	}
	if agentcore.ReadGrantFromContext(ctx) != "" || agentcore.WriteGrantFromContext(ctx) != "" {
		return nil, nil, false, errors.New("this pane would depend on a one-call path grant and cannot be reused; choose a cwd inside the workspace or grant the directory for the session")
	}
	if network && !g.network(ctx) {
		return nil, nil, false, errors.New("pane/browser launch requires reviewed network permission")
	}
	if len(argv) == 0 {
		argv = defaultPaneArgv()
	}
	if g.full() && !browser && !agentcore.SandboxRequestedFromContext(ctx) {
		return argv, func() {}, false, nil
	}
	browserOutside := browser && (g.full() || runtime.GOOS == "darwin" && agentcore.BrowserRuntimeGrantedFromContext(ctx))
	if browser && runtime.GOOS == "darwin" {
		if agentcore.SandboxRequestedFromContext(ctx) || seatbelt.ModeFromEnv() == seatbelt.ModeEnforce {
			return nil, nil, false, errors.New("Chromium's own sandbox cannot initialize beneath macOS Seatbelt; sandbox enforce refuses a browser runtime exception")
		}
		if !browserOutside {
			return nil, nil, false, errors.New("controlled macOS browser launch needs a one-call browser-runtime decision from the approval gate; Chromium's own sandbox stays enabled")
		}
	}
	if !browserOutside && g.Runner == nil {
		// Windows has never had an OS sandbox implementation. Refusing every
		// controlled pane there would disable the terminal while the bash tool
		// keeps running unconfined, so the GUI terminal gets the same honest
		// fallback: isolated=false, with a scrubbed environment supplied by the
		// GUI process launcher. tuios still fails closed because the daemon has
		// no way to accept that environment.
		if gui && !browser && runtime.GOOS == "windows" &&
			!agentcore.SandboxRequestedFromContext(ctx) &&
			seatbelt.ModeFromEnv() != seatbelt.ModeEnforce {
			return argv, func() {}, false, nil
		}
		return nil, nil, false, errors.New("no OS sandbox is available for controlled panes; nothing was launched. Linux: install bubblewrap; macOS: use full-access mode for an unconfined pane; Windows: only the GUI terminal supports an unconfined pane")
	}
	home, err := os.MkdirTemp("", "golder-pane-home-")
	if err != nil {
		return nil, nil, false, err
	}
	cleanHome := func() { _ = os.RemoveAll(home) }
	env, err := exec.LookPath("env")
	if err != nil {
		cleanHome()
		return nil, nil, false, err
	}
	clean := []string{env, "-i", "PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir()}
	clean = append(clean, presentationEnv()...)
	if browser {
		clean = append(clean, "CFFIXED_USER_HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "config"), "XDG_CACHE_HOME="+filepath.Join(home, "cache"))
	}
	clean = append(clean, argv...)
	if browserOutside {
		return clean, cleanHome, false, nil
	}
	policy := seatbelt.CallPolicy{Network: network, OwnTerminal: !browser, ReadDirs: []string{home}, WriteDirs: []string{home}, ExtensionState: g.extensionState}
	policy.ReadOnlyFilesystem = g.InspectOnly && !browser
	if browser {
		// Only the consented, derived dedicated profile is admitted, never an
		// arbitrary -profile-dir or the user's personal Chrome directories.
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] != "-profile-dir" {
				continue
			}
			path := argv[i+1]
			name := strings.TrimSuffix(filepath.Base(path), ".profile")
			want, err := persistentBrowserProfile(g.Root, name, false)
			if err == nil && path == want && g.profileAllowed(name) {
				policy.ReadDirs = append(policy.ReadDirs, path)
				policy.WriteDirs = append(policy.WriteDirs, path)
				if g.conversation() != "" {
					if shared, err := browserpool.Options(path, browserLoginProfile(g.Root, name), ""); err == nil {
						if err := browserpool.Prepare(shared); err != nil {
							cleanHome()
							return nil, nil, false, err
						}
						policy.ReadDirs = append(policy.ReadDirs, shared.StateDir, shared.RuntimeDir)
						policy.WriteDirs = append(policy.WriteDirs, shared.StateDir, shared.RuntimeDir)
					}
				}
			}
		}
	}
	policy.ReadFiles = append(policy.ReadFiles, runtimeFiles...)
	seatbelt.RefusedPaths(&policy)
	// One-call directory/file grants are decided by consent, never by arguments.
	if p := agentcore.ReadGrantFromContext(ctx); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			policy.ReadDirs = append(policy.ReadDirs, p)
		} else {
			policy.ReadFiles = append(policy.ReadFiles, p)
		}
	}
	if p := agentcore.WriteGrantFromContext(ctx); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			policy.WriteDirs = append(policy.WriteDirs, p)
		} else {
			policy.WriteFiles = append(policy.WriteFiles, p)
		}
	}
	wrapped, cleanup, err := g.Runner.SandboxCall(clean, cwd, policy)
	if err != nil {
		cleanHome()
		return nil, nil, false, fmt.Errorf("create pane sandbox: %w", err)
	}
	return wrapped, func() {
		if cleanup != nil {
			cleanup()
		}
		cleanHome()
	}, true, nil
}

// defaultPaneArgv picks an interactive shell for a new pane. Windows has no
// bash by default and the old "bash --noprofile --norc" default failed before
// the pane could open.
func defaultPaneArgv() []string {
	if runtime.GOOS != "windows" {
		return []string{"bash", "--noprofile", "--norc"}
	}
	shell := resolveShell("", "windows", shellLookPath)
	switch shell.kind {
	case "powershell":
		return []string{shell.path, "-NoLogo", "-NoProfile"}
	case "bash":
		return []string{shell.path, "--noprofile", "--norc"}
	default:
		return []string{shell.path}
	}
}

// presentationEnv carries the display identity the pane's terminal declared.
// It is presentation, not authority: it never carries credentials or grants.
// The values are validated so a pane environment cannot inject another
// assignment or a control sequence into the scrubbed child.
func presentationEnv() []string {
	var out []string
	term := false
	for _, name := range []string{"TERM", "COLORTERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION"} {
		value, ok := os.LookupEnv(name)
		if !ok || !safePresentationValue(value) {
			continue
		}
		out = append(out, name+"="+value)
		term = term || name == "TERM"
	}
	if !term {
		out = append(out, "TERM=xterm-256color")
	}
	return out
}

func safePresentationValue(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return false
		}
	}
	return true
}

func (g *ControlGuard) launch(ctx context.Context, c *tuiosctl.Client, p tuiosctl.NewWindowParams, network, browser, beside bool) (tuiosctl.NewWindowResult, error) {
	g.launchMu.Lock()
	defer g.launchMu.Unlock()
	// Reap exited helpers and their temporary profiles before applying the cap.
	if err := g.reap(ctx, c); err != nil {
		return tuiosctl.NewWindowResult{}, err
	}
	g.mu.Lock()
	full := len(g.panes) >= 64
	g.mu.Unlock()
	if full {
		return tuiosctl.NewWindowResult{}, errors.New("controlled pane limit reached; close an owned pane first")
	}
	var runtimeFiles []string
	if browser && len(p.Command) > 0 {
		runtimeFiles = []string{p.Command[0]}
	}
	argv, cleanup, isolated, err := g.launchArgvFor(ctx, p.Command, p.Cwd, network, browser, runtimeFiles...)
	if err != nil {
		return tuiosctl.NewWindowResult{}, err
	}
	p.Command = argv
	p.Grants = []string{"none"} // even a network-enabled helper cannot drive the daemon
	if g.TaskOwned && p.Workspace == 0 {
		beside = true
	}
	if g.TaskOwned {
		if err := ctx.Err(); err != nil {
			cleanup()
			return tuiosctl.NewWindowResult{}, err
		}
		// Finish the in-flight request so normal task cancellation does not
		// discard the exact ID of a pane the daemon already created.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
	}
	var res tuiosctl.NewWindowResult
	if beside {
		res, err = c.NewWindowInCallerWorkspace(ctx, p)
	} else {
		res, err = c.NewWindow(ctx, p)
	}
	if err != nil || res.WindowID == "" {
		cleanup()
		if err == nil {
			err = errors.New("daemon did not identify the new pane")
		}
		return res, err
	}
	g.mu.Lock()
	g.panes[res.WindowID] = controlledPane{cwd: p.Cwd, network: network, isolated: isolated, browser: browser, cleanup: cleanup,
		browserRuntime: browser && !isolated && (g.full() || runtime.GOOS == "darwin" && agentcore.BrowserRuntimeGrantedFromContext(ctx)),
		sealed:         agentcore.ReadGrantFromContext(ctx) != "" || agentcore.WriteGrantFromContext(ctx) != "", policy: controlPolicyStamp()}
	g.mu.Unlock()
	return res, nil
}

func (g *ControlGuard) reap(ctx context.Context, c *tuiosctl.Client) error {
	g.mu.Lock()
	n := len(g.panes) + len(g.externalPanes)
	g.mu.Unlock()
	if n == 0 {
		return nil
	}
	list, err := c.ListWindows(ctx)
	if err != nil {
		return err
	}
	if list.Total > len(list.Windows) {
		return errors.New("incomplete pane listing; no ownership records were removed")
	}
	live := map[string]bool{}
	for _, w := range list.Windows {
		live[w.WindowID] = true
	}
	g.mu.Lock()
	var gone []string
	known := make(map[string]bool, len(g.panes)+len(g.externalPanes))
	for id := range g.panes {
		known[id] = true
	}
	for id := range g.externalPanes {
		known[id] = true
	}
	for id := range known {
		if !live[id] {
			gone = append(gone, id)
		}
	}
	g.mu.Unlock()
	for _, id := range gone {
		g.release(id)
	}
	return nil
}

func (g *ControlGuard) cwd(raw string) (string, error) {
	if raw == "" {
		raw = g.Root
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(g.Root, raw)
	}
	cwd, err := filepath.EvalSymlinks(raw)
	if err == nil && g.InspectOnly && !insidePath(g.Root, cwd) {
		return "", errors.New("managed pane cwd must be inside the agent project")
	}
	return cwd, err
}

// A persistent sandbox cannot be narrowed in place. Refuse more input after
// grants change rather than letting a stale OS profile outlive a revocation.
func controlPolicyStamp() [32]byte {
	p := seatbelt.CallPolicy{ReadDirs: seatbelt.ReadableRoots(), WriteDirs: seatbelt.WritableRoots()}
	seatbelt.RefusedPaths(&p)
	raw, _ := json.Marshal(p)
	return sha256.Sum256(raw)
}

type controlGuardKey struct{}

func controlFloor(ctx context.Context, tool string, raw json.RawMessage) error {
	v := (judge.Chain{}).Classify(ctx, tool, raw)
	if v.Level == judge.Deny {
		return fmt.Errorf("%s blocked by static floor: %s", tool, strings.Join(v.Reasons, "; "))
	}
	return nil
}

func withControlGuard(ctx context.Context, g *ControlGuard) context.Context {
	return context.WithValue(ctx, controlGuardKey{}, g)
}
func controlGuardFrom(ctx context.Context) *ControlGuard {
	g, _ := ctx.Value(controlGuardKey{}).(*ControlGuard)
	return g
}
