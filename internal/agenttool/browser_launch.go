package agenttool

// Starting a browser used to be three things a person had to remember: a
// profile directory, a control socket under the workspace, and the export that
// tells golder where the socket is. None of that is a decision — it is setup.
// The agent runs it itself: inside a tuios pane it opens a pane with the right
// argv, waits for the socket, adopts it for the session and records the pane's
// identity so a later close can prove what it is closing.
//
// Two programs can be that pane. golder's own binary is the default once main
// has told this package that `golder browse` exists (ConfigureEmbeddedBrowser);
// an installed kitty-browse is the compatible fallback. This package never
// guesses that some other executable understands "browse": the capability is
// set by main, from the process that actually implements it.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/browserstartup"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/tuiosctl"
)

const (
	browserProfileMaxAge = 14 * 24 * time.Hour
	// browserSocketWait bounds how long a new pane has to create its endpoint.
	browserSocketWait = 25 * time.Second
	// The native host also needs a startup deadline before its socket exists.
	browserNativeStartupWait = 45 * time.Second
	// browserProbeTimeout bounds the identity probe that follows.
	browserProbeTimeout = 5 * time.Second
)

var (
	embeddedBrowserMu sync.RWMutex
	// embeddedBrowserExecutable is this process's own binary, set only by main
	// when it also wires `golder <exe> browse` to a real implementation.
	embeddedBrowserExecutable string
	// embeddedBrowserErr keeps a rejected configuration visible: a caller that
	// asked for the built-in pane gets a reason, not a silent fallback.
	embeddedBrowserErr    error
	nativeBrowserMu       sync.RWMutex
	nativeBrowserLauncher NativeBrowserLauncher
	nativeBrowserAborter  NativeBrowserAborter
)

// NativeBrowserRequest is a validated GUI-hosted browser launch. Paths and the
// login identity are derived by the browser tool; the model cannot supply them.
type NativeBrowserRequest struct {
	URL, Socket, ProfileDir, LoginProfile, ProxyServer string
	ConversationID, Instance                           string
	Project                                            string
	OwnerID                                            string
	LeaseID                                            string
}

// NativeBrowserLauncher starts a headless browser control host and returns once
// its owner-only socket is listening. The host owns its lifecycle independently
// of the individual tool-call context.
type NativeBrowserLauncher func(context.Context, NativeBrowserRequest) error

// NativeBrowserAborter releases exactly one launch if a later readiness or
// metadata step fails. It must not close an existing co-owner's view.
type NativeBrowserAborter func(context.Context, NativeBrowserRequest) error

// ConfigureNativeBrowserLauncher installs a process-wide launcher for hosts
// such as the desktop GUI that render browser frames without a tuios pane.
func ConfigureNativeBrowserLauncher(launch NativeBrowserLauncher) {
	nativeBrowserMu.Lock()
	nativeBrowserLauncher = launch
	nativeBrowserMu.Unlock()
}

func ConfigureNativeBrowserAborter(abort NativeBrowserAborter) {
	nativeBrowserMu.Lock()
	nativeBrowserAborter = abort
	nativeBrowserMu.Unlock()
}

// NativeBrowserLauncherAvailable reports whether this process can open a
// browser without a terminal pane.
func NativeBrowserLauncherAvailable() bool {
	nativeBrowserMu.RLock()
	defer nativeBrowserMu.RUnlock()
	return nativeBrowserLauncher != nil
}

func launchNativeBrowser(ctx context.Context, req NativeBrowserRequest) error {
	nativeBrowserMu.RLock()
	launch := nativeBrowserLauncher
	nativeBrowserMu.RUnlock()
	if launch == nil {
		return errors.New("native browser host is unavailable")
	}
	return launch(ctx, req)
}

func abortNativeBrowser(ctx context.Context, req NativeBrowserRequest) error {
	nativeBrowserMu.RLock()
	abort := nativeBrowserAborter
	nativeBrowserMu.RUnlock()
	if abort == nil {
		return errors.New("native browser launch cleanup is unavailable; inspect the view manually")
	}
	return abort(ctx, req)
}

// ConfigureEmbeddedBrowser tells the browser tool that this executable can
// start a browser pane itself, with `"<exe>" browse -profile-dir DIR
// -control-socket SOCKET URL`. main calls it once with its own
// os.Executable(); nothing here assumes an arbitrary binary supports "browse".
//
// An empty executable disables the built-in pane again (kitty-browse remains
// the fallback), which is also how tests restore the state they found. A
// configuration that cannot work is refused immediately and left visible to
// browserPaneSpec instead of being silently ignored.
func ConfigureEmbeddedBrowser(executable string) error {
	exe := strings.TrimSpace(executable)
	embeddedBrowserMu.Lock()
	defer embeddedBrowserMu.Unlock()
	embeddedBrowserExecutable, embeddedBrowserErr = "", nil
	if exe == "" {
		return nil
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		embeddedBrowserErr = fmt.Errorf(
			"golder cannot start its own browser pane on %s: the browser draws into a tuios pane, which needs a Unix terminal; install kitty-browse for that platform instead",
			runtime.GOOS)
		return embeddedBrowserErr
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		embeddedBrowserErr = fmt.Errorf("resolve %q as the browser executable: %w", exe, err)
		return embeddedBrowserErr
	}
	info, err := os.Stat(abs)
	if err != nil {
		embeddedBrowserErr = fmt.Errorf("browser executable %s: %w", abs, err)
		return embeddedBrowserErr
	}
	if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		embeddedBrowserErr = fmt.Errorf("browser executable %s is not an executable file", abs)
		return embeddedBrowserErr
	}
	embeddedBrowserExecutable = abs
	return nil
}

// embeddedBrowser returns the configured executable, "" when the built-in pane
// is off, and the reason when the configuration was refused.
func embeddedBrowser() (string, error) {
	embeddedBrowserMu.RLock()
	defer embeddedBrowserMu.RUnlock()
	return embeddedBrowserExecutable, embeddedBrowserErr
}

// EmbeddedBrowserConfigured reports whether golder can start its own browser
// pane right now.
func EmbeddedBrowserConfigured() bool {
	exe, err := embeddedBrowser()
	return exe != "" && err == nil
}

// BrowserLaunchAvailable reports whether this process can start a browser pane
// at all: its own `browse` when main configured one, or an external
// kitty-browse. Registration uses it, so the tool appears without kitty-browse
// on PATH once the built-in pane is configured.
func BrowserLaunchAvailable() bool {
	if EmbeddedBrowserConfigured() || NativeBrowserLauncherAvailable() {
		return true
	}
	_, err := exec.LookPath("kitty-browse")
	return err == nil
}

// KittyBrowseAvailable keeps the name existing callers use. It now answers for
// both launch programs, because "can a browser be started here" is the question
// callers actually have.
func KittyBrowseAvailable() bool { return BrowserLaunchAvailable() }

// browserPaneSpec is the pane command for a browser named name, pointed at url.
// Fresh controlled browsers use a stable project-default profile outside the
// checkout, shared by the person and agents. Separately authorized named login
// profiles live beside it. The workspace keeps only socket/identity metadata.
func browserPaneSpec(cwd, name, url string) (paneSpec, error) {
	return browserPaneSpecFor(cwd, name, name, url)
}

func browserPaneSpecFor(cwd, name, profileName, url string) (paneSpec, error) {
	return browserPaneSpecWithProfile(cwd, name, profileName, url, "")
}

func browserPaneSpecWithProfile(cwd, name, profileName, url, persistent string, conversation ...string) (paneSpec, error) {
	if err := checkBrowserName(name); err != nil {
		return paneSpec{}, err
	}
	dir := browserStateDir(cwd)
	// The directory holds profiles with live sessions, so it is owner-only even
	// when it already existed with a looser mode, and it is never reached through
	// a symlink a checkout could contain (ensureBrowserDir).
	if err := ensureBrowserDir(dir); err != nil {
		return paneSpec{}, fmt.Errorf("browser state directory %s must be owner-only and real: %w", dir, err)
	}
	// Remove legacy workspace profiles only after they are old and no live
	// control socket still names them. New fresh launches no longer create one.
	pruneBrowserProfiles(dir, "", time.Now())
	persistent = effectiveBrowserProfileName(persistent)
	profile, err := persistentBrowserProfile(cwd, persistent, true)
	if err != nil {
		return paneSpec{}, err
	}
	if err := privatepath.EnsureDir(profile); err != nil {
		return paneSpec{}, fmt.Errorf("browser profile %s holds logins and must be owner-only: %w", profile, err)
	}
	scoped := len(conversation) > 0 && conversation[0] != ""
	var socket string
	if scoped {
		opts, e := browserpool.Options(profile, browserLoginProfile(cwd, persistent), "")
		if e != nil {
			return paneSpec{}, e
		}
		socket = browserhost.ViewSocket(opts.RuntimeDir, browserhost.ViewID(conversation[0], name+"/"+persistent))
	} else {
		socket, err = browserControlSocketPath(cwd, name)
	}
	if err != nil {
		return paneSpec{}, err
	}
	if _, err := os.Lstat(socket); !scoped && err == nil {
		if staleBrowserSocket(socket) {
			if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
				return paneSpec{}, fmt.Errorf("remove stale browser socket: %w", err)
			}
		} else {
			// A live (or unprobeable) endpoint keeps its path; give the new
			// instance its own socket instead of unlinking a possibly busy one.
			var suffix [4]byte
			if _, err := rand.Read(suffix[:]); err != nil {
				return paneSpec{}, err
			}
			socket = strings.TrimSuffix(socket, ".sock") + fmt.Sprintf("-%x.sock", suffix)
			if len(socket) > unixSocketPathLimit {
				return paneSpec{}, fmt.Errorf("browser control socket %s would exceed the %d-byte Unix socket path limit; stop the browser already using %s or move the workspace to a shorter path",
					socket, unixSocketPathLimit, dir)
			}
		}
	} else if !scoped && !os.IsNotExist(err) {
		return paneSpec{}, err
	}
	argv, err := browserPaneArgv(socket, profile, url)
	if err != nil {
		return paneSpec{}, err
	}
	argv = append(append(append([]string{}, argv[:len(argv)-1]...), "-login-profile", browserLoginProfile(cwd, persistent)), url)
	return paneSpec{
		Name: name, Kind: "browser", Socket: socket, URL: url,
		Profile: profile, PersistentProfile: persistent, RecordName: profileName,
		Embedded: EmbeddedBrowserConfigured(), Argv: argv,
	}, nil
}

// browserPaneArgv is the command line for one browser pane. golder's own binary
// gets a subcommand; an external kitty-browse takes the same flags directly.
func browserPaneArgv(socket, profile, url string) ([]string, error) {
	var argv []string
	if exe, err := embeddedBrowser(); err != nil {
		return nil, err
	} else if exe != "" {
		argv = []string{exe, "browse"}
	} else if NativeBrowserLauncherAvailable() {
		argv = []string{"native-browser-host"}
	} else {
		bin, err := exec.LookPath("kitty-browse")
		if err != nil {
			return nil, fmt.Errorf("no browser can be started here: %s", kittyBrowseHint())
		}
		argv = []string{bin}
	}
	// The documented host setting must survive the scrubbed child environment.
	// Resolve it in the trusted launcher as one literal flag argument, not by
	// forwarding an ambient environment or accepting arbitrary tool argv.
	if chrome := strings.TrimSpace(os.Getenv("KITTY_BROWSE_CHROME")); chrome != "" {
		bin, err := exec.LookPath(chrome)
		if err != nil {
			return nil, fmt.Errorf("KITTY_BROWSE_CHROME %q: %w", chrome, err)
		}
		abs, err := filepath.Abs(bin)
		if err != nil {
			return nil, fmt.Errorf("KITTY_BROWSE_CHROME: %w", err)
		}
		argv = append(argv, "-chrome", abs)
	}
	if profile == "" {
		argv = append(argv, "-private")
	} else {
		argv = append(argv, "-profile-dir", profile)
	}
	return append(argv, "-control-socket", socket, url), nil
}

func staleBrowserSocket(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// pruneBrowserProfiles removes profiles from browser names that have not been
// used for a while. The active name is always kept: tests and ad-hoc debugging
// otherwise leave one full Chromium profile per name under .golder/browser.
func pruneBrowserProfiles(dir, keep string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), ".profile") {
			continue
		}
		if entry.Name() == keep+".profile" {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < browserProfileMaxAge {
			continue
		}
		if browserProfileIsLive(dir, entry.Name()) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
	}
}

func browserProfileIsLive(dir, profileName string) bool {
	name := strings.TrimSuffix(profileName, ".profile")
	meta, err := readBrowserMetadata(filepath.Join(dir, name+".browser.json"))
	if err != nil || canonicalBrowserSocket(meta.Profile) != canonicalBrowserSocket(filepath.Join(dir, profileName)) {
		return false
	}
	info, err := os.Lstat(meta.Socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	// false means live OR not safely classifiable. Pruning is deliberately
	// conservative around a socket another process may still own.
	return !staleBrowserSocket(meta.Socket)
}

// browserWindowParams applies only to newly created, managed browser panes.
// The daemon closes the exact pane when its browser command exits, even if the
// creating agent or workspace client has already disconnected.
func browserWindowParams(cwd string, spec paneSpec) tuiosctl.NewWindowParams {
	return tuiosctl.NewWindowParams{
		Name: spec.Name, Cwd: cwd, Command: spec.Argv, Focus: false,
		CloseOnExit: true, RequireCloseOnExit: true,
	}
}

// startBrowserPane opens a pane running a browser and adopts the socket it
// creates. It returns the socket and the pane id.
func startBrowserPane(ctx context.Context, cwd, name, url string, dial func(context.Context) (*tuiosctl.Client, error)) (string, string, error) {
	return startBrowserPaneWithProfile(ctx, cwd, name, url, "", dial)
}

func startBrowserPaneWithProfile(ctx context.Context, cwd, name, url, profile string, dial func(context.Context) (*tuiosctl.Client, error)) (string, string, error) {
	g := controlGuardFrom(ctx)
	spec, err := controlledBrowserSpecWithProfile(g, cwd, name, url, profile)
	if err != nil {
		return "", "", err
	}
	c, err := dial(ctx)
	if err != nil {
		return "", "", err
	}
	defer c.Close()
	res, err := g.launch(ctx, c, browserWindowParams(cwd, spec), true, true, true)
	if err != nil {
		return "", "", fmt.Errorf("start %s: %w", spec.program(), err)
	}
	if _, err := waitAndAdoptBrowserPane(ctx, c, cwd, spec, res.WindowID, browserSocketWait); err != nil {
		return "", res.WindowID, err
	}
	return spec.Socket, res.WindowID, nil
}

// startNativeBrowserWithProfile starts a GUI-hosted headless browser using the
// same validated socket, profile, proxy and ownership policy as a pane launch.
func startNativeBrowserWithProfile(ctx context.Context, cwd, name, url, profile string) (string, error) {
	g := controlGuardFrom(ctx)
	spec, err := controlledBrowserSpecWithProfile(g, cwd, name, url, profile)
	if err != nil {
		return "", err
	}
	if agentcore.SandboxRequestedFromContext(ctx) || seatbelt.ModeFromEnv() == seatbelt.ModeEnforce {
		return "", errors.New("native browser cannot satisfy required outer sandbox containment")
	}
	if runtime.GOOS == "darwin" && !g.full() && !agentcore.BrowserRuntimeGrantedFromContext(ctx) {
		return "", errors.New("native browser requires the reviewed browser runtime authorization")
	}
	req := NativeBrowserRequest{
		URL: url, Socket: spec.Socket, ProfileDir: spec.Profile,
		LoginProfile: browserLoginProfile(cwd, spec.PersistentProfile), ProxyServer: spec.ProxyServer,
		ConversationID: spec.ConversationID, Instance: spec.Instance, Project: cwd, OwnerID: g.id, LeaseID: spec.LeaseID,
	}
	startup, cancel := context.WithTimeout(ctx, browserNativeStartupWait)
	err = launchNativeBrowser(startup, req)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return "", nativeBrowserStartupTimeout(spec.ProxyMode, err)
		}
		return "", fmt.Errorf("start native browser: %w", err)
	}
	rollback := func(cause error) (string, error) {
		if req.ConversationID == "" {
			return "", cause
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if cleanupErr := abortNativeBrowser(cleanup, req); cleanupErr != nil {
			return "", errors.Join(cause, fmt.Errorf("browser launch cleanup: %w", cleanupErr))
		}
		return "", cause
	}
	if err := waitForBrowserSocket(ctx, spec.Socket, browserSocketWait); err != nil {
		return rollback(err)
	}
	client, err := browserctl.Dial(spec.Socket)
	if err != nil {
		return rollback(err)
	}
	defer client.CloseIdleConnections()
	probe, cancel := context.WithTimeout(ctx, browserProbeTimeout)
	defer cancel()
	info, err := client.Info(probe)
	if err != nil {
		return rollback(fmt.Errorf("native browser control endpoint is not ready: %w", err))
	}
	if info.APIVersion != browserctl.APIVersion || info.BrowserID == "" {
		return rollback(fmt.Errorf("native browser endpoint is not a compatible %s browser", browserctl.APIVersion))
	}
	recordName, hubEpoch := browserGenerationRecord(probe, cwd, spec, info.BrowserID, g.id)
	if spec.ConversationID != "" && hubEpoch == "" {
		return rollback(errors.New("native browser owner generation could not be verified"))
	}
	ownerID := ""
	if hubEpoch != "" {
		ownerID = g.id
	}
	if err := writeBrowserMetadata(browserMetadataPath(cwd, recordName), browserMetadata{
		Name: recordName, Socket: spec.Socket, Profile: spec.Profile,
		PersistentProfile: spec.PersistentProfile, Program: "native-browser-host", BrowserID: info.BrowserID,
		ConversationID: spec.ConversationID, Instance: spec.Instance, OwnerID: ownerID, HubEpoch: hubEpoch, LeaseID: leaseIDForRecord(hubEpoch, spec.LeaseID),
	}); err != nil {
		return rollback(fmt.Errorf("record native browser owner: %w", err))
	}
	if g != nil {
		g.rememberNativeBrowser(info.BrowserID, spec.Socket, spec.PersistentProfile, spec.ProxyMode)
	}
	g.selectBrowser(spec.Socket)
	return spec.Socket, nil
}

func nativeBrowserStartupTimeout(proxyMode string, cause error) error {
	hint := "check Chromium startup and network connectivity"
	if proxyMode == browserProxyModeDirect {
		hint += "; browser proxy is off, enable it in Settings → Proxy or use /proxy browser on if this site needs it"
	} else if proxyMode == browserProxyModeProxy {
		hint += "; browser proxy is enabled, check the configured proxy is running and reachable"
	}
	return fmt.Errorf("native browser startup exceeded %s: %w; %s. A timeout does not identify the cause", browserNativeStartupWait, cause, hint)
}

// adoptBrowserPane turns "a pane was created" into "a browser we can prove the
// identity of". It waits for the control socket, proves the endpoint is a
// compatible browser, and records the exact pane id and browserId, which is
// what a later close needs before it sends a quit.
func adoptBrowserPane(ctx context.Context, cwd string, spec paneSpec, windowID string, wait time.Duration) (browserPaneRecord, error) {
	return adoptBrowserPaneWithExit(ctx, cwd, spec, windowID, wait, nil)
}

type browserPaneExit struct {
	code *int
	err  error
}

func waitAndAdoptBrowserPane(ctx context.Context, c *tuiosctl.Client, cwd string, spec paneSpec, windowID string, wait time.Duration) (browserPaneRecord, error) {
	if spec.StartupReport != "" {
		defer os.Remove(spec.StartupReport)
	}
	wctx, cancel := context.WithCancel(ctx)
	exit := make(chan browserPaneExit, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := c.WaitFor(wctx, tuiosctl.WaitParams{Window: windowID, Condition: "window-exit", Timeout: wait})
		if err == nil && !res.Matched {
			err = errors.New("daemon did not report a matching browser exit event")
		}
		exit <- browserPaneExit{code: res.ExitCode, err: err}
	}()
	record, err := adoptBrowserPaneWithExit(ctx, cwd, spec, windowID, wait, exit)
	cancel()
	<-done
	if err != nil {
		// External browsers lack the embedded startup report. Capture their
		// screen if it is still present; an exited pane may already be gone.
		if spec.StartupReport == "" {
			captureCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			if screen, e := c.CapturePane(captureCtx, windowID, "recent", 40, false); e == nil && screen.Content != "" {
				if r, makeErr := browserstartup.New(""); makeErr == nil {
					_, _ = r.Write([]byte(screen.Content))
					r.Fail(err, 1)
					err = errors.New(r.Snapshot().Message())
				}
			}
			stop()
		}
		// A readiness timeout, probe failure or cancellation does not prove
		// process exit. Leave a still-running pane alone; close-on-exit removes
		// it if and when its command actually terminates.
	}
	return record, err
}

func adoptBrowserPaneWithExit(ctx context.Context, cwd string, spec paneSpec, windowID string, wait time.Duration, exited <-chan browserPaneExit) (browserPaneRecord, error) {
	if err := waitForBrowserStartup(ctx, spec, wait, exited); err != nil {
		return browserPaneRecord{}, fmt.Errorf("%s in pane %s: %w", spec.program(), windowID, err)
	}
	cBrowser, err := browserctl.Dial(spec.Socket)
	if err != nil {
		return browserPaneRecord{}, err
	}
	defer cBrowser.CloseIdleConnections()
	probeCtx, cancel := context.WithTimeout(ctx, browserProbeTimeout)
	defer cancel()
	info, err := cBrowser.Info(probeCtx)
	if err != nil {
		return browserPaneRecord{}, fmt.Errorf("new browser control endpoint is not ready: %w", err)
	}
	if info.APIVersion != browserctl.APIVersion || info.BrowserID == "" {
		return browserPaneRecord{}, fmt.Errorf("new control endpoint is not a compatible %s browser", browserctl.APIVersion)
	}
	recordName := spec.Name
	if spec.Profile != "" {
		recordName = strings.TrimSuffix(filepath.Base(spec.Profile), ".profile")
	}
	if spec.RecordName != "" {
		recordName = spec.RecordName
	}
	guard := controlGuardFrom(ctx)
	ownerID, hubEpoch := "", ""
	if guard != nil {
		recordName, hubEpoch = browserGenerationRecord(probeCtx, cwd, spec, info.BrowserID, guard.id)
		if hubEpoch != "" {
			ownerID = guard.id
		}
	}
	record := browserPaneRecord{
		Root: cwd, Name: recordName, WindowID: windowID, Socket: spec.Socket,
		Program: spec.baseName(), BrowserID: info.BrowserID, Embedded: spec.Embedded,
		ConversationID: spec.ConversationID, Instance: spec.Instance, Profile: spec.Profile, PersistentProfile: spec.PersistentProfile,
		OwnerID: ownerID, HubEpoch: hubEpoch, LeaseID: leaseIDForRecord(hubEpoch, spec.LeaseID),
	}
	rememberBrowserPane(record)
	if guard != nil {
		guard.rememberBrowser(info.BrowserID, spec.Socket, windowID, spec.PersistentProfile, spec.ProxyMode)
	}
	// The metadata is what discovery and a later session read. Losing it is not
	// fatal for this session, so it does not fail the pane.
	_ = writeBrowserMetadata(browserMetadataPath(cwd, recordName), browserMetadata{
		Name: recordName, Socket: spec.Socket, Profile: spec.Profile,
		PersistentProfile: spec.PersistentProfile,
		WindowID:          windowID, Program: record.Program, BrowserID: info.BrowserID, Embedded: spec.Embedded,
		ConversationID: spec.ConversationID, Instance: spec.Instance, OwnerID: ownerID, HubEpoch: hubEpoch, LeaseID: leaseIDForRecord(hubEpoch, spec.LeaseID),
	})
	controlGuardFrom(ctx).selectBrowser(spec.Socket)
	return record, nil
}

// Wait on readiness, bounded startup status, and the daemon's actual exit
// event together. An unsupported legacy wait verb disables only that signal;
// the startup report still reports errors promptly.
func waitForBrowserStartup(ctx context.Context, spec paneSpec, d time.Duration, exited <-chan browserPaneExit) error {
	if d <= 0 {
		d = browserSocketWait
	}
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	lastPhase := "starting"
	for {
		if spec.StartupReport != "" {
			if r, err := browserstartup.Read(spec.StartupReport); err == nil {
				lastPhase = r.Phase
				if r.State == "failed" {
					return errors.New(r.Message())
				}
				if spec.Socket == "" && r.State == "ready" {
					return nil
				} // display-only operator viewer
			}
		}
		if info, err := os.Stat(spec.Socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-exited:
			if e.err != nil {
				var de *tuiosctl.Error
				if errors.As(e.err, &de) && de.Code == "window_not_found" {
					if spec.StartupReport != "" {
						if r, err := browserstartup.Read(spec.StartupReport); err == nil && r.State == "failed" {
							return errors.New(r.Message())
						}
					}
					return fmt.Errorf("browser pane was removed before startup completed (phase=%s)", lastPhase)
				}
				exited = nil
				continue
			}
			if spec.StartupReport != "" {
				if r, err := browserstartup.Read(spec.StartupReport); err == nil && r.State == "failed" {
					return errors.New(r.Message())
				}
			}
			if e.code != nil {
				return fmt.Errorf("browser pane exited before its control interface was ready (exit code %d, phase=%s)", *e.code, lastPhase)
			}
			return fmt.Errorf("browser pane exited before its control interface was ready (phase=%s)", lastPhase)
		case <-deadline.C:
			return fmt.Errorf("browser readiness timed out after %s (last phase=%s, control socket=%s); this is not evidence that Chromium is missing", d, lastPhase, spec.Socket)
		case <-tick.C:
		}
	}
}

// waitForBrowserSocket waits for the control socket to appear, bounded by both
// the budget and the caller's context. The pane command can exit immediately
// (no Chromium, a bad flag), so a caller that is cancelled or has a shorter
// deadline must not be held for the full budget.
func waitForBrowserSocket(ctx context.Context, path string, d time.Duration) error {
	if d <= 0 {
		d = browserSocketWait
	}
	deadline := time.Now().Add(d)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if browserEndpointReady(ctx, path) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("its control socket %s did not appear within %s", path, d)
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// kittyBrowseHint points at a built binary the PATH missed, because the common
// case is a checkout that was built but never linked.
func kittyBrowseHint() string {
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "kitty-browse"))
	}
	candidates = append(candidates,
		filepath.Join("/usr/local/bin", "kitty-browse"),
		filepath.Join("/opt/homebrew/bin", "kitty-browse"))
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return fmt.Sprintf("found %s; add %s to PATH", p, filepath.Dir(p))
		}
	}
	return "install kitty-browse with the release installer, or symlink it into a directory on PATH"
}
