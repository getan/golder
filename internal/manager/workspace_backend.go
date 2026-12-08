package manager

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	"github.com/getan/golder/internal/tuiosctl"
	"github.com/getan/golder/internal/workerproto"
	workspacehost "github.com/getan/golder/internal/workspace"
)

// WorkspaceBackend adapts the existing named-workspace daemon to manager's
// Backend. New workspaces run in a detached headless child so they outlive the
// manager process.
type WorkspaceBackend struct {
	Version    string
	Executable string

	mu        sync.Mutex
	processes map[string]*exec.Cmd
	specs     map[string]workerEndpoint
	peers     map[string]*workerproto.Peer
	sink      WorkerEventSink
}

type workerEndpoint struct {
	socket string
	token  string
}

func NewWorkspaceBackend(version string) *WorkspaceBackend {
	return &WorkspaceBackend{Version: version, processes: make(map[string]*exec.Cmd), specs: make(map[string]workerEndpoint), peers: make(map[string]*workerproto.Peer)}
}

// SetWorkerEventSink installs the manager event sink before any worker is used.
func (b *WorkspaceBackend) SetWorkerEventSink(sink WorkerEventSink) {
	b.mu.Lock()
	b.sink = sink
	b.mu.Unlock()
}

// Close releases persistent GWP connections.
func (b *WorkspaceBackend) Close() error {
	b.mu.Lock()
	peers := b.peers
	b.peers = make(map[string]*workerproto.Peer)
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

func (b *WorkspaceBackend) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	workspace := req.Workspace
	if workspace == "" {
		workspace = req.Name
	}
	opts, err := workspacecmd.Prepare([]string{"new", workspace, "--headless", "-C", req.Project}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	socketPath, tokenFile, err := createWorkerEndpoint(opts, req)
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
	startedNow := false
	if !opts.Exists {
		if err := b.startWorkspaceProcess(ctx, opts, agentArgs); err != nil {
			return Worker{}, err
		}
		startedNow = true
	} else {
		status, err := b.status(ctx, opts)
		if err != nil {
			return Worker{}, err
		}
		if !status.Running {
			// Start with the worker argv so the session's default pane IS the
			// worker; starting without it would leave a second, plain agent pane
			// that discovery reports but no GWP endpoint can reach.
			if err := b.startWorkspaceProcess(ctx, opts, agentArgs); err != nil {
				return Worker{}, err
			}
			startedNow = true
		}
	}
	statusOpts, err := workspacecmd.Prepare([]string{"status", workspace}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	status, err := b.status(ctx, statusOpts)
	if err != nil {
		return Worker{}, err
	}
	var windows tuiosctl.WindowList
	if len(status.Panes) > 0 {
		_ = json.Unmarshal(status.Panes, &windows)
	}
	agents := agentWindows(windows)
	var paneID string
	if startedNow && len(agents) > 0 {
		paneID = agents[0].WindowID
	} else {
		created, err := b.createPane(ctx, statusOpts, req.Project, agentArgs)
		if err != nil {
			return Worker{}, err
		}
		paneID = created.WindowID
	}
	worker := Worker{
		ID: workspace + "/" + paneID, Workspace: workspace, PaneID: paneID,
		ConversationID: paneID, WorkerInstance: status.Instance + ":" + paneID,
		SessionID: workspace, Project: req.Project, Provider: req.Provider,
		Model: req.Model, Thinking: req.Thinking, Role: req.Role,
		Capabilities: req.Capabilities, Status: WorkerReady, PID: status.PID,
		Template: req.Template, GWPSocket: socketPath, GWPTokenFile: tokenFile, StartedAt: time.Now().UTC(),
	}
	b.mu.Lock()
	b.specs[worker.ID] = workerEndpoint{socket: socketPath, token: tokenFile}
	b.mu.Unlock()
	ok = true
	return worker, nil
}

func (b *WorkspaceBackend) StartWorker(ctx context.Context, worker Worker) (Worker, error) {
	workspace, paneID, err := splitWorkerID(worker.ID)
	if err != nil {
		return Worker{}, err
	}
	opts, err := workspacecmd.Prepare([]string{"status", workspace}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	worker.GWPSocket, worker.GWPTokenFile, err = b.ensureEndpoint(opts, worker)
	if err != nil {
		return Worker{}, err
	}
	status, err := b.status(ctx, opts)
	if err != nil {
		return Worker{}, err
	}
	if status.Running {
		if paneID == "" {
			return b.refreshWorker(ctx, worker, status)
		}
		var windows tuiosctl.WindowList
		if len(status.Panes) > 0 {
			_ = json.Unmarshal(status.Panes, &windows)
		}
		for _, window := range windows.Windows {
			if window.WindowID == paneID {
				return b.refreshWorker(ctx, worker, status)
			}
		}
		// The workspace is up but the pane is gone (a plain stop closes the
		// pane). Recreate it with the worker's own GWP endpoint so the worker
		// identity stays stable while its pane/instance metadata changes.
		created, err := b.createPane(ctx, opts, worker.Project, workerAgentArgs(CreateWorkerRequest{
			Name: worker.ID, Project: worker.Project, Provider: worker.Provider,
			Model: worker.Model, Thinking: worker.Thinking,
		}, worker.GWPSocket, worker.GWPTokenFile))
		if err != nil {
			return Worker{}, err
		}
		worker.PaneID = created.WindowID
		worker.ConversationID = created.WindowID
		worker.WorkerInstance = status.Instance + ":" + created.WindowID
		worker.Status = WorkerReady
		worker.PID = status.PID
		worker.StartedAt = time.Now().UTC()
		return worker, nil
	}
	startOpts, err := workspacecmd.Prepare([]string{"run", workspace, "--headless"}, workspacecmd.Deps{})
	if err != nil {
		return Worker{}, err
	}
	if err := b.startWorkspaceProcess(ctx, startOpts, workerAgentArgs(CreateWorkerRequest{
		Name: worker.ID, Project: worker.Project, Provider: worker.Provider,
		Model: worker.Model, Thinking: worker.Thinking,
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
	return b.refreshWorker(ctx, worker, status)
}

func (b *WorkspaceBackend) refreshWorker(ctx context.Context, worker Worker, status workspaceStatus) (Worker, error) {
	var windows tuiosctl.WindowList
	if len(status.Panes) > 0 {
		_ = json.Unmarshal(status.Panes, &windows)
	}
	agents := agentWindows(windows)
	if len(agents) > 0 {
		worker.PaneID = agents[0].WindowID
		worker.ConversationID = agents[0].WindowID
		worker.WorkerInstance = status.Instance + ":" + agents[0].WindowID
	}
	worker.Status = WorkerReady
	worker.PID = status.PID
	return worker, nil
}

func (b *WorkspaceBackend) StopWorker(ctx context.Context, worker Worker) error {
	b.closePeer(worker.ID)
	workspace, paneID, err := splitWorkerID(worker.ID)
	if err != nil {
		return err
	}
	// The pane id can change when a stopped worker is restarted; the registry's
	// metadata is newer than the id the worker was created under.
	if worker.PaneID != "" {
		paneID = worker.PaneID
	}
	if paneID == "" {
		opts, err := workspacecmd.Prepare([]string{"stop", workspace}, workspacecmd.Deps{})
		if err != nil {
			return err
		}
		backend := &workspacehost.Backend{Version: b.Version}
		return backend.Stop(ctx, opts)
	}
	opts, err := workspacecmd.Prepare([]string{"status", workspace}, workspacecmd.Deps{})
	if err != nil {
		return err
	}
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
	err := b.StopWorker(ctx, worker)
	b.removeWorkerEndpoint(worker)
	return err
}

// ensureEndpoint returns the worker's GWP endpoint, creating one for a worker
// that was discovered rather than created by this manager. The token file is
// owner-only, and the endpoint is idempotent so a restart reuses it.
func (b *WorkspaceBackend) ensureEndpoint(opts workspacecmd.Options, worker Worker) (string, string, error) {
	if worker.GWPSocket != "" && worker.GWPTokenFile != "" {
		b.mu.Lock()
		b.specs[worker.ID] = workerEndpoint{socket: worker.GWPSocket, token: worker.GWPTokenFile}
		b.mu.Unlock()
		return worker.GWPSocket, worker.GWPTokenFile, nil
	}
	b.mu.Lock()
	existing, ok := b.specs[worker.ID]
	b.mu.Unlock()
	if !ok {
		socket, token, err := createWorkerEndpoint(opts, CreateWorkerRequest{Name: worker.ID, Project: worker.Project})
		if err != nil {
			return "", "", err
		}
		b.mu.Lock()
		b.specs[worker.ID] = workerEndpoint{socket: socket, token: token}
		b.mu.Unlock()
		return socket, token, nil
	}
	return existing.socket, existing.token, nil
}

func (b *WorkspaceBackend) removeWorkerEndpoint(worker Worker) {
	b.mu.Lock()
	entry, ok := b.specs[worker.ID]
	delete(b.specs, worker.ID)
	b.mu.Unlock()
	socket, token := worker.GWPSocket, worker.GWPTokenFile
	if ok {
		socket, token = entry.socket, entry.token
	}
	removeEndpointFiles(socket, token)
}

func removeEndpointFiles(socket, token string) {
	_ = os.Remove(socket)
	_ = os.Remove(token)
}

func (b *WorkspaceBackend) Send(ctx context.Context, worker Worker, method string, params json.RawMessage) error {
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		return err
	}
	channel := workerproto.ChannelControl
	switch method {
	case "task.assign", "task.reopen":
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
		return err
	}
	return nil
}

// SyncWorker dials a worker and keeps the connection just long enough to drain
// notifications it buffered while no manager was attached (a finished review,
// progress after the one-shot CLI exited). Events arrive immediately after the
// channel open; the wait continues until the stream has been quiet for a short
// interval so a worker that sends several events is fully drained.
func (b *WorkspaceBackend) SyncWorker(ctx context.Context, worker Worker) error {
	if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
		return errors.New("manager: worker has no GWP endpoint")
	}
	token, err := os.ReadFile(worker.GWPTokenFile)
	if err != nil {
		return fmt.Errorf("manager: read worker token: %w", err)
	}
	conn, err := workerproto.Dial(ctx, worker.GWPSocket)
	if err != nil {
		return err
	}
	session, err := workerproto.NewClientSessionWithToken(conn, strings.TrimSpace(string(token)))
	if err != nil {
		_ = conn.Close()
		return err
	}
	activity := make(chan struct{}, 1)
	peer := workerproto.NewPeer(session, workerproto.HandlerFunc(func(ctx context.Context, _ workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
		select {
		case activity <- struct{}{}:
		default:
		}
		b.mu.Lock()
		sink := b.sink
		b.mu.Unlock()
		if sink != nil {
			return nil, sink.HandleWorkerEvent(ctx, worker.ID, method, params)
		}
		return nil, nil
	}))
	go peer.Serve()
	defer peer.Close()

	quiet := 400 * time.Millisecond
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-peer.Done():
			return nil
		case <-timer.C:
			return nil
		case <-activity:
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(quiet)
		}
	}
}

// SyncPending drains buffered worker events. It returns the number of workers
// contacted and the first error; a worker that cannot be reached does not stop
// the others.
func (m *Manager) SyncPending(ctx context.Context) (int, error) {
	syncer, ok := m.backend.(interface {
		SyncWorker(context.Context, Worker) error
	})
	if !ok {
		return 0, nil
	}
	synced := 0
	var first error
	for _, worker := range m.registry.List() {
		if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
			continue
		}
		if err := syncer.SyncWorker(ctx, worker); err != nil {
			if first == nil {
				first = fmt.Errorf("%s: %w", worker.ID, err)
			}
			continue
		}
		synced++
	}
	return synced, first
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
	token, err := os.ReadFile(worker.GWPTokenFile)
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
	peer := workerproto.NewPeer(session, workerproto.HandlerFunc(func(ctx context.Context, _ workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
		b.mu.Lock()
		sink := b.sink
		b.mu.Unlock()
		if sink != nil {
			return nil, sink.HandleWorkerEvent(ctx, worker.ID, method, params)
		}
		return nil, nil
	}))
	b.mu.Lock()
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

func createWorkerEndpoint(opts workspacecmd.Options, req CreateWorkerRequest) (socketPath, tokenFile string, err error) {
	if opts.SocketDir == "" {
		return "", "", errors.New("manager: workspace has no socket directory")
	}
	sum := sha256.Sum256([]byte(opts.Session + "\x00" + req.Name))
	name := hex.EncodeToString(sum[:12])
	socketPath = filepath.Join(opts.SocketDir, "manager-"+name+".sock")
	tokenDir := filepath.Join(golderhome.Dir(), "manager", "workers")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		return "", "", err
	}
	tokenFile = filepath.Join(tokenDir, name+".token")
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(tokenFile, []byte(hex.EncodeToString(buf)+"\n"), 0o600); err != nil {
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
	client, err := tuiosctl.Dial(ctx, tuiosctl.Options{Socket: opts.Socket, Session: opts.Session, Version: "golder-manager"})
	if err != nil {
		return tuiosctl.NewWindowResult{}, err
	}
	defer client.Close()
	command := append([]string{b.executable()}, agentArgs...)
	return client.NewWindow(ctx, tuiosctl.NewWindowParams{
		Name: "manager-worker", Cwd: project, Command: command,
		Grants: []string{"read", "write", "fan"}, Focus: false, CloseOnExit: true,
	})
}

func (b *WorkspaceBackend) startWorkspaceProcess(ctx context.Context, opts workspacecmd.Options, agentArgs []string) error {
	args := []string{"workspace", string(opts.Command), opts.Session, "--headless"}
	if opts.Command == workspacecmd.CommandNew && opts.Cwd != "" {
		args = append(args, "-C", opts.Cwd)
	}
	if len(agentArgs) > 0 {
		args = append(args, "--")
		args = append(args, agentArgs...)
	}
	cmd := exec.Command(b.executable(), args...)
	cmd.Stdin = nil
	cmd.Stderr = os.Stderr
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
			var doc map[string]any
			if json.Unmarshal([]byte(line), &doc) != nil || doc["running"] != true {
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
		command := strings.ToLower(window.ForegroundCmd + " " + window.Title)
		if strings.Contains(command, "golder") {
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
