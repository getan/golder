package workspacebackend

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/cli/workspacecmd"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/hostcompat"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/tuiosctl"
	"github.com/getan/golder/internal/workerproto"
	workspacehost "github.com/getan/golder/internal/workspace"
)

type (
	Worker              = manager.Worker
	CreateWorkerRequest = manager.CreateWorkerRequest
	Subscription        = manager.Subscription
	WorkerReplay        = manager.WorkerReplay
	WorkerHello         = manager.WorkerHello
)

const (
	WorkerReady   = manager.WorkerReady
	WorkerStopped = manager.WorkerStopped
	WorkerUnknown = manager.WorkerUnknown
)

var _ manager.Backend = (*WorkspaceBackend)(nil)

// WorkspaceBackend adapts the existing named-workspace daemon to manager's
// Backend. New workspaces run in a detached headless child so they outlive the
// manager process.
type WorkspaceBackend struct {
	Version    string
	Executable string

	mu        sync.Mutex
	processes map[string]*exec.Cmd
	peers     map[string]*workerproto.Peer
	closed    bool
}

func NewWorkspaceBackend(version string) *WorkspaceBackend {
	return &WorkspaceBackend{Version: version, processes: make(map[string]*exec.Cmd), peers: make(map[string]*workerproto.Peer)}
}

// Close releases persistent GWP connections.
func (b *WorkspaceBackend) Close() error {
	b.mu.Lock()
	peers := b.peers
	b.peers = make(map[string]*workerproto.Peer)
	b.closed = true
	b.mu.Unlock()
	var first error
	for _, peer := range peers {
		if err := peer.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

type workspaceStatus struct {
	Running  bool            `json:"running"`
	PID      int             `json:"pid"`
	Instance string          `json:"instance"`
	Session  string          `json:"session"`
	Cwd      string          `json:"cwd"`
	Panes    json.RawMessage `json:"panes"`
}

func (b *WorkspaceBackend) ListWorkers(ctx context.Context) ([]Worker, error) {
	sessions, err := workspacecmd.Discover(golderhome.Dir())
	if err != nil {
		return nil, err
	}
	var out []Worker
	for _, opts := range sessions {
		if opts.Legacy {
			continue
		}
		status, statusErr := b.status(ctx, opts)
		if statusErr != nil || opts.DiscoveryError != "" {
			out = append(out, Worker{ID: opts.Session + "/workspace", Workspace: opts.Session, Project: opts.Cwd, Status: WorkerUnknown})
			continue
		}
		var windows tuiosctl.WindowList
		if status.Running && len(status.Panes) > 0 {
			_ = json.Unmarshal(status.Panes, &windows)
		}
		agents := agentWindows(windows)
		if len(agents) == 0 {
			workerStatus := WorkerStopped
			if status.Running {
				workerStatus = WorkerUnknown
			}
			out = append(out, Worker{ID: opts.Session + "/workspace", Workspace: opts.Session, Project: status.Cwd, Status: workerStatus, PID: status.PID, WorkerInstance: status.Instance})
			continue
		}
		for _, window := range agents {
			out = append(out, Worker{
				ID: opts.Session + "/" + window.WindowID, Workspace: opts.Session,
				PaneID: window.WindowID, ConversationID: window.WindowID,
				WorkerInstance: status.Instance + ":" + window.WindowID,
				Project:        status.Cwd, Status: WorkerReady, PID: status.PID,
			})
		}
	}
	return out, nil
}

// DefaultWorkerWorkspace names the current Golder session when launched in a
// pane. This is only a routing hint until the daemon verifies it at creation.
func (b *WorkspaceBackend) DefaultWorkerWorkspace(name string) string {
	if hostcompat.Resolve(os.Getenv).Multiplexer == hostcompat.MuxGolder {
		if session := tuiosctl.FromEnv().Session; session != "" {
			return session
		}
	}
	return name
}

func (b *WorkspaceBackend) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	req, err := resolveTemplate(req)
	if err != nil {
		return Worker{}, err
	}
	workspace := req.Workspace
	if workspace == "" {
		workspace = b.DefaultWorkerWorkspace(req.Name)
	}
	statusOpts, err := workspacecmd.Prepare([]string{"status", "--session", workspace}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	if statusOpts.Host == hostcompat.MuxGolder {
		pane := tuiosctl.FromEnv()
		if pane.Session == "" || pane.PaneID == "" || pane.Socket == "" {
			return Worker{}, errors.New("manager: cannot identify the current Golder workspace pane")
		}
		if workspace != pane.Session {
			return Worker{}, fmt.Errorf("manager: from inside Golder workspace %q, create workers in that workspace; use a plain terminal to manage a different one", pane.Session)
		}
		if !statusOpts.Exists || statusOpts.Socket != pane.Socket {
			return Worker{}, errors.New("manager: current pane does not match a recorded Golder workspace")
		}
	}
	var status workspaceStatus
	if statusOpts.Exists {
		status, err = b.status(ctx, statusOpts)
		if err != nil {
			return Worker{}, err
		}
	}
	opts := statusOpts
	if !status.Running {
		if statusOpts.Host != hostcompat.MuxNone {
			return Worker{}, errors.New("manager: no running target workspace; start it from a plain terminal instead of nesting a daemon")
		}
		opts, err = workspacecmd.Prepare([]string{"new", "--session", workspace, "--headless", "-C", req.Project}, workspacecmd.Deps{})
		if err != nil {
			return Worker{}, err
		}
	}
	socketPath, tokenFile, err := createWorkerEndpoint(opts)
	if err != nil {
		return Worker{}, err
	}
	ok := false
	defer func() {
		if !ok {
			removeEndpointFiles(socketPath, tokenFile)
		}
	}()
	agentArgs := workerAgentArgs(req, socketPath, tokenFile)
	var paneID string
	if !status.Running {
		// Bootstrap the named workspace with the worker as its first pane.
		if err := b.startWorkspaceProcess(ctx, opts, agentArgs); err != nil {
			return Worker{}, err
		}
		statusOpts, err = workspacecmd.Prepare([]string{"status", "--session", workspace}, workspacecmd.Deps{})
		if err != nil {
			return Worker{}, err
		}
	} else {
		created, err := b.createPane(ctx, statusOpts, req.Project, agentArgs)
		if err != nil {
			return Worker{}, err
		}
		paneID = created.WindowID
		if paneID == "" {
			return Worker{}, errors.New("manager: workspace did not return the created worker pane ID")
		}
	}
	// Only clean up a pane returned by our own NewWindow call. On a failed
	// workspace bootstrap, do not guess which pane belongs to us.
	defer func() {
		if !ok && paneID != "" {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = b.closePane(cleanup, statusOpts, paneID)
		}
	}()
	status, err = b.status(ctx, statusOpts)
	if err != nil {
		return Worker{}, err
	}
	worker := Worker{
		ID: workspace + "/" + paneID, Workspace: workspace, PaneID: paneID,
		ConversationID: paneID, WorkerInstance: status.Instance + ":" + paneID,
		SessionID: workspace, Project: req.Project, Provider: req.Provider,
		Model: req.Model, Thinking: req.Thinking, Role: req.Role,
		Capabilities: req.Capabilities, Status: WorkerReady, PID: status.PID,
		Template: req.Template, GWPSocket: socketPath, GWPTokenFile: tokenFile, StartedAt: time.Now().UTC(),
	}
	worker, err = b.bindWorker(ctx, worker, status)
	if err != nil {
		return Worker{}, err
	}
	worker.ID = workspace + "/" + worker.PaneID
	ok = true
	return worker, nil
}

func (b *WorkspaceBackend) StartWorker(ctx context.Context, worker Worker) (Worker, error) {
	if worker.GWPSocket == "" || worker.PaneID == "" {
		return Worker{}, errors.New("manager: discovered panes are read-only; create an opted-in worker")
	}
	workspace, paneID := worker.Workspace, worker.PaneID
	opts, err := workspacecmd.Prepare([]string{"status", workspace}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	status, err := b.status(ctx, opts)
	if err != nil {
		return Worker{}, err
	}
	if status.Running {
		var windows tuiosctl.WindowList
		if len(status.Panes) > 0 {
			_ = json.Unmarshal(status.Panes, &windows)
		}
		for _, window := range windows.Windows {
			if window.WindowID == paneID && worker.WorkerInstance == status.Instance+":"+paneID {
				return b.bindWorker(ctx, worker, status)
			}
		}
	}
	// Bootstrap a new endpoint after an exited pane; a stale socket is never
	// unlinked by a listener, and cannot be mistaken for the new process.
	oldSocket, oldToken := worker.GWPSocket, worker.GWPTokenFile
	worker.GWPSocket, worker.GWPTokenFile, err = createWorkerEndpoint(opts)
	if err != nil {
		return Worker{}, err
	}
	bound := false
	defer func() {
		if bound {
			removeEndpointFiles(oldSocket, oldToken)
		} else {
			removeEndpointFiles(worker.GWPSocket, worker.GWPTokenFile)
		}
	}()
	b.closePeer(worker.ID)
	if status.Running {
		// The workspace is up but the pane is gone (a plain stop closes the
		// pane). Recreate it with the worker's own GWP endpoint so the worker
		// identity stays stable while its pane/instance metadata changes.
		created, err := b.createPane(ctx, opts, worker.Project, workerAgentArgs(CreateWorkerRequest{
			Name: worker.ID, Project: worker.Project, Provider: worker.Provider,
			Model: worker.Model, Thinking: worker.Thinking, Capabilities: worker.Capabilities,
		}, worker.GWPSocket, worker.GWPTokenFile))
		if err != nil {
			return Worker{}, err
		}
		worker.PaneID = created.WindowID
		status, err = b.status(ctx, opts)
		if err == nil {
			var started Worker
			started, err = b.bindWorker(ctx, worker, status)
			if err == nil {
				bound = true
				return started, nil
			}
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = b.closePane(cleanup, opts, created.WindowID)
		return Worker{}, err
	}
	startOpts, err := workspacecmd.Prepare([]string{"run", "--session", workspace, "--headless"}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	if err := b.startWorkspaceProcess(ctx, startOpts, workerAgentArgs(CreateWorkerRequest{
		Name: worker.ID, Project: worker.Project, Provider: worker.Provider,
		Model: worker.Model, Thinking: worker.Thinking, Capabilities: worker.Capabilities,
	}, worker.GWPSocket, worker.GWPTokenFile)); err != nil {
		return Worker{}, err
	}
	statusOpts, err := workspacecmd.Prepare([]string{"status", workspace}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	status, err = b.status(ctx, statusOpts)
	if err != nil {
		return Worker{}, err
	}
	worker.PaneID = ""
	started, err := b.bindWorker(ctx, worker, status)
	bound = err == nil
	return started, err
}

func (b *WorkspaceBackend) bindWorker(ctx context.Context, worker Worker, status workspaceStatus) (Worker, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Initial startup may not yet have assigned the logical id. Key the hello
	// connection separately from the eventual control connection.
	probe := worker
	probe.ID = worker.GWPSocket
	peer, err := b.ensurePeer(ctx, probe)
	if err != nil {
		return Worker{}, err
	}
	defer b.closePeer(probe.ID)
	var hello WorkerHello
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		return Worker{}, fmt.Errorf("manager: worker hello: %w", err)
	}
	if hello.PaneID == "" || worker.PaneID != "" && hello.PaneID != worker.PaneID {
		return Worker{}, errors.New("manager: hello does not identify the expected pane")
	}
	var windows tuiosctl.WindowList
	if !status.Running || status.Instance == "" || json.Unmarshal(status.Panes, &windows) != nil {
		return Worker{}, errors.New("manager: workspace ownership could not be verified")
	}
	for _, window := range windows.Windows {
		if window.WindowID == hello.PaneID {
			worker.PaneID, worker.ConversationID = hello.PaneID, hello.PaneID
			worker.WorkerInstance = status.Instance + ":" + hello.PaneID
			worker.Status, worker.PID = WorkerReady, hello.PID
			worker.Project, worker.Provider, worker.Model = hello.Project, hello.Provider, hello.Model
			// A worker that cannot build a request should say so before a task is
			// dispatched, not after it fails minutes later.
			if !hello.ProviderReady {
				worker.LastError = hello.ProviderIssue
			} else {
				worker.LastError = ""
			}
			worker.StartedAt = time.Now().UTC()
			return worker, nil
		}
	}
	return Worker{}, errors.New("manager: hello pane is not in the named workspace")
}

func (b *WorkspaceBackend) StopWorker(ctx context.Context, worker Worker) error {
	if worker.GWPSocket == "" || worker.PaneID == "" {
		return errors.New("manager: discovered panes are read-only")
	}
	if worker.Status == WorkerStopped {
		return nil
	}
	opts, err := workspacecmd.Prepare([]string{"status", worker.Workspace}, workspacecmd.Deps{})
	if err != nil {
		return err
	}
	status, err := b.status(ctx, opts)
	if err != nil || !status.Running {
		return err
	}
	if status.Instance+":"+worker.PaneID != worker.WorkerInstance {
		return errors.New("manager: workspace instance changed; refusing to close the pane")
	}
	var listed tuiosctl.WindowList
	if err := json.Unmarshal(status.Panes, &listed); err != nil {
		return err
	}
	present := false
	for _, window := range listed.Windows {
		present = present || window.WindowID == worker.PaneID
	}
	if !present {
		return nil
	}
	if err := b.Send(ctx, worker, "worker.cancel", nil); err != nil {
		return fmt.Errorf("manager: worker cancellation not confirmed: %w", err)
	}
	b.closePeer(worker.ID)
	return b.closePane(ctx, opts, worker.PaneID)
}

func (b *WorkspaceBackend) closePane(ctx context.Context, opts workspacecmd.Options, paneID string) error {
	client, err := tuiosctl.Dial(ctx, tuiosctl.Options{Socket: opts.Socket, Session: opts.Session, Version: "golder-manager"})
	if err != nil {
		return err
	}
	defer client.Close()
	windows, err := client.ListWindows(ctx)
	if err != nil {
		return err
	}
	for _, window := range windows.Windows {
		if window.WindowID == paneID {
			return client.CloseWindow(ctx, paneID)
		}
	}
	return nil
}

func (b *WorkspaceBackend) DestroyWorker(ctx context.Context, worker Worker, force bool) error {
	// Destroying a worker closes its agent pane. The named workspace and its
	// record are retained; StopWhenEmpty handles an empty daemon.
	if err := b.StopWorker(ctx, worker); err != nil {
		return err
	}
	removeEndpointFiles(worker.GWPSocket, worker.GWPTokenFile)
	return nil
}

func removeEndpointFiles(socket, token string) {
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(socket)
	}
	_ = os.Remove(token)
}

func (b *WorkspaceBackend) Send(ctx context.Context, worker Worker, method string, params json.RawMessage) error {
	timeout := 6 * time.Second
	if method == "worker.cancel" {
		// Cancel waits for the attempt, including its bounded pane cleanup.
		timeout = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		return err
	}
	channel := workerproto.ChannelControl
	switch method {
	case "task.assign", "task.reopen", "task.advise", "task.request_evidence", "worker.send":
		channel = workerproto.ChannelTask
	case "worker.question", "manager.answer":
		channel = workerproto.ChannelQA
	}
	if err := peer.Call(ctx, channel, method, params, nil); err != nil {
		// A failed call usually means the worker was restarted or its endpoint
		// went away. Drop the stale connection so the next call dials fresh; do
		// not retry this one, because a mutating request whose outcome is unknown
		// must not be replayed.
		b.closePeer(worker.ID)
		var rpcErr *workerproto.RPCError
		if errors.As(err, &rpcErr) {
			return &manager.WorkerRejectedError{Err: err}
		}
		return err
	}
	return nil
}

// Replay sends an authenticated, read-only subscription request. No mutating
// request is retried when a connection goes away.
func (b *WorkspaceBackend) Replay(ctx context.Context, worker Worker, req Subscription) (WorkerReplay, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		return WorkerReplay{}, err
	}
	params, _ := json.Marshal(req)
	var result WorkerReplay
	if err := peer.Call(ctx, workerproto.ChannelEvents, "worker.subscribe", params, &result); err != nil {
		b.closePeer(worker.ID)
		return WorkerReplay{}, err
	}
	return result, nil
}

func (b *WorkspaceBackend) ensurePeer(ctx context.Context, worker Worker) (*workerproto.Peer, error) {
	b.mu.Lock()
	if peer := b.peers[worker.ID]; peer != nil {
		b.mu.Unlock()
		return peer, nil
	}
	b.mu.Unlock()
	if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
		return nil, errors.New("manager: worker has no GWP endpoint")
	}
	token, err := privatepath.ReadFile(worker.GWPTokenFile, 0o600, 256)
	if err != nil {
		return nil, fmt.Errorf("manager: read worker token: %w", err)
	}
	conn, err := dialWorker(ctx, worker.GWPSocket)
	if err != nil {
		return nil, err
	}
	session, err := workerproto.NewClientSessionWithToken(conn, strings.TrimSpace(string(token)))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	peer := workerproto.NewPeer(session, nil)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = peer.Close()
		return nil, errors.New("manager: worker backend closed")
	}
	if existing := b.peers[worker.ID]; existing != nil {
		b.mu.Unlock()
		_ = peer.Close()
		return existing, nil
	}
	b.peers[worker.ID] = peer
	b.mu.Unlock()
	go peer.Serve()
	go func() {
		<-peer.Done()
		b.mu.Lock()
		if b.peers[worker.ID] == peer {
			delete(b.peers, worker.ID)
		}
		b.mu.Unlock()
	}()
	return peer, nil
}

func (b *WorkspaceBackend) closePeer(id string) {
	b.mu.Lock()
	peer := b.peers[id]
	delete(b.peers, id)
	b.mu.Unlock()
	if peer != nil {
		_ = peer.Close()
	}
}

func dialWorker(ctx context.Context, endpoint string) (net.Conn, error) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := workerproto.Dial(ctx, endpoint)
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("manager: dial worker: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func createWorkerEndpoint(opts workspacecmd.Options) (socketPath, tokenFile string, err error) {
	dir := opts.SocketDir
	if dir == "" {
		// An explicit workspace --socket can live in a shared directory.
		// Keep GWP in our private runtime root instead of using (or chmod'ing)
		// the directory the operator selected for the workspace socket.
		dir = workspacecmd.RuntimeDir(os.Getenv)
		if err := privatepath.EnsureDir(dir); err != nil {
			return "", "", fmt.Errorf("manager: worker runtime directory: %w", err)
		}
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", err
	}
	name := hex.EncodeToString(nonce[:])
	socketPath = filepath.Join(dir, "gw-"+name+".sock")
	tokenDir := filepath.Join(golderhome.Dir(), "manager", "workers")
	if err := privatepath.EnsureDir(tokenDir); err != nil {
		return "", "", err
	}
	tokenFile = filepath.Join(tokenDir, name+".token")
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	f, err := os.OpenFile(tokenFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", err
	}
	_, err = f.WriteString(hex.EncodeToString(buf) + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(tokenFile)
		return "", "", err
	}
	return socketPath, tokenFile, nil
}

func (b *WorkspaceBackend) status(ctx context.Context, opts workspacecmd.Options) (workspaceStatus, error) {
	backend := &workspacehost.Backend{Version: b.Version}
	data, err := backend.Status(ctx, opts)
	if err != nil {
		return workspaceStatus{}, err
	}
	var status workspaceStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return workspaceStatus{}, err
	}
	return status, nil
}

func (b *WorkspaceBackend) createPane(ctx context.Context, opts workspacecmd.Options, project string, agentArgs []string) (tuiosctl.NewWindowResult, error) {
	target := tuiosctl.Options{Socket: opts.Socket, Session: opts.Session, Version: "golder-manager"}
	if opts.Host == hostcompat.MuxGolder {
		pane := tuiosctl.FromEnv()
		if !opts.Exists || pane.Session != opts.Session || pane.Socket != opts.Socket || pane.PaneID == "" {
			return tuiosctl.NewWindowResult{}, errors.New("manager: worker pane must be created in the current recorded Golder workspace")
		}
		target.PaneID, target.Proof = pane.PaneID, pane.Proof
	}
	client, err := tuiosctl.Dial(ctx, target)
	if err != nil {
		return tuiosctl.NewWindowResult{}, err
	}
	defer client.Close()
	command := append([]string{b.executable()}, agentArgs...)
	params := tuiosctl.NewWindowParams{
		Name: "manager-worker", Cwd: project, Command: command,
		Focus: false, CloseOnExit: true,
	}
	if target.PaneID != "" {
		// Bind the connection to the caller's real pane; this also preserves
		// its daemon-side grants when identity had to be proved by token.
		var caller struct {
			Pane    bool   `json:"pane"`
			Window  string `json:"window"`
			Session string `json:"session"`
		}
		err := client.CallInto(ctx, "pane-grants", map[string]string{"pane_id": target.PaneID, "pane_token": target.Proof}, &caller)
		if err != nil || !caller.Pane || caller.Window != target.PaneID || caller.Session != target.Session {
			return tuiosctl.NewWindowResult{}, errors.New("manager: cannot verify the caller pane in the current Golder workspace")
		}
		return client.NewWindowInCallerWorkspace(ctx, params)
	}
	return client.NewWindow(ctx, params)
}

func (b *WorkspaceBackend) startWorkspaceProcess(ctx context.Context, opts workspacecmd.Options, agentArgs []string) error {
	args := []string{"workspace", string(opts.Command), opts.Session, "--headless"}
	if opts.Command == workspacecmd.CommandNew && opts.Cwd != "" {
		args = append(args, "-C", opts.Cwd)
	}
	if opts.Command == workspacecmd.CommandRun {
		args = []string{"workspace", "run", "--session", opts.Session, "--headless"}
	}
	if len(agentArgs) > 0 {
		args = append(args, "--")
		args = append(args, agentArgs...)
	}
	cmd := exec.Command(b.executable(), args...)
	cmd.Stdin = nil
	// The daemon outlives this command. It must not inherit the caller's
	// stderr pipe, otherwise a caller collecting output waits for daemon exit.
	cmd.Stderr = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b.mu.Lock()
	b.processes[opts.Session] = cmd
	b.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		b.mu.Lock()
		if b.processes[opts.Session] == cmd {
			delete(b.processes, opts.Session)
		}
		b.mu.Unlock()
	}()
	ready := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		line, err := reader.ReadString('\n')
		if err == nil {
			var doc workspacecmd.StartResult
			if json.Unmarshal([]byte(line), &doc) != nil || doc.Session != opts.Session || doc.Socket != opts.Socket || doc.Instance == "" {
				err = errors.New("workspace returned invalid readiness document")
			}
		}
		go func() { _, _ = io.Copy(io.Discard, reader) }()
		ready <- err
	}()
	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return ctx.Err()
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New("workspace readiness timed out")
	}
}

func (b *WorkspaceBackend) executable() string {
	if b.Executable != "" {
		return b.Executable
	}
	if path, err := os.Executable(); err == nil {
		return path
	}
	return "golder"
}

func workerAgentArgs(req CreateWorkerRequest, socketPath, tokenFile string) []string {
	args := []string{"manager-worker", "--socket", socketPath, "--token-file", tokenFile, "--project", req.Project}
	if len(req.Capabilities) != 0 {
		args = append(args, "--capabilities", strings.Join(req.Capabilities, ","))
	}
	if req.Provider != "" {
		args = append(args, "--provider", req.Provider)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Thinking != "" {
		args = append(args, "--thinking-level", req.Thinking)
	}
	return args
}

func agentWindows(list tuiosctl.WindowList) []tuiosctl.Window {
	var out []tuiosctl.Window
	for _, window := range list.Windows {
		command := strings.Fields(window.ForegroundCmd)
		if (len(command) > 0 && strings.TrimSuffix(filepath.Base(command[0]), ".exe") == "golder" && (len(command) == 1 || command[1] != "browse")) || window.AgentState != "" && window.AgentState != "none" {
			out = append(out, window)
		}
	}
	return out
}

func splitWorkerID(id string) (string, string, error) {
	workspace, paneID, ok := strings.Cut(id, "/")
	if !ok || workspace == "" {
		return "", "", fmt.Errorf("manager: invalid worker id %q", id)
	}
	return workspace, paneID, nil
}
