package localbackend

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/swarmlease"
	"github.com/getan/golder/internal/workerproto"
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

var _ manager.Backend = (*Backend)(nil)

// Backend runs Swarm workers as direct child processes of the GUI. It uses the
// same worker protocol and ownership fencing as the TUI but does not depend on
// the terminal workspace daemon or its renderer.
type Backend struct {
	Version    string
	Executable string

	mu        sync.Mutex
	processes map[string]*workerProcess
	peers     map[string]*workerproto.Peer
	launches  map[string]*manager.WorkerLaunch
	owner     *swarmlease.Lease
	ownerID   string
	closed    bool
	instance  string
}

type workerProcess struct {
	worker  manager.Worker
	cmd     *exec.Cmd
	socket  string
	token   string
	done    chan struct{}
	exitErr error
	exited  bool
}

func New(version string) *Backend {
	var seed [12]byte
	_, _ = rand.Read(seed[:])
	return &Backend{
		Version: version, instance: hex.EncodeToString(seed[:]),
		processes: make(map[string]*workerProcess),
		peers:     make(map[string]*workerproto.Peer),
		launches:  make(map[string]*manager.WorkerLaunch),
	}
}

func (b *Backend) SetSwarmOwner(owner *swarmlease.Lease, sessionID string) {
	b.mu.Lock()
	b.owner, b.ownerID = owner, sessionID
	b.mu.Unlock()
}

func (b *Backend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	peers := b.peers
	b.peers = make(map[string]*workerproto.Peer)
	type closingProcess struct {
		proc   *workerProcess
		exited bool
	}
	procs := make([]closingProcess, 0, len(b.processes))
	for _, proc := range b.processes {
		procs = append(procs, closingProcess{proc: proc, exited: proc.exited})
	}
	b.processes = make(map[string]*workerProcess)
	b.launches = make(map[string]*manager.WorkerLaunch)
	b.mu.Unlock()
	var first error
	for _, peer := range peers {
		if err := peer.Close(); err != nil && first == nil {
			first = err
		}
	}
	for _, entry := range procs {
		if !entry.exited && entry.proc.cmd != nil && entry.proc.cmd.Process != nil {
			_ = entry.proc.cmd.Process.Kill()
			select {
			case <-entry.proc.done:
			case <-time.After(2 * time.Second):
			}
		}
		removeEndpointFiles(entry.proc.socket, entry.proc.token)
	}
	return first
}

func (b *Backend) ListWorkers(context.Context) ([]Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Worker, 0, len(b.processes))
	for _, proc := range b.processes {
		if proc.exited {
			continue
		}
		out = append(out, proc.worker)
	}
	return out, nil
}

func (b *Backend) DefaultWorkerWorkspace(name string) string { return name }

func (b *Backend) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	if req.Launch == nil {
		return Worker{}, errors.New("swarm: current session launch configuration is required")
	}
	req.Provider, req.Model, req.Thinking = req.Launch.Provider, req.Launch.Model, req.Launch.Thinking
	req, err := resolveTemplate(req)
	if err != nil {
		return Worker{}, err
	}
	workspace := req.Workspace
	if workspace == "" {
		workspace = b.DefaultWorkerWorkspace(req.Name)
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Worker{}, errors.New("manager: worker backend closed")
	}
	if req.RequireNewWorkspace {
		for _, proc := range b.processes {
			if proc.worker.Workspace == workspace {
				b.mu.Unlock()
				return Worker{}, errors.New("swarm: generated workspace already exists; choose a different worker name")
			}
		}
	}
	instance := b.instance
	b.mu.Unlock()
	socketPath, tokenFile, name, err := createWorkerEndpoint()
	if err != nil {
		return Worker{}, err
	}
	ok := false
	defer func() {
		if !ok {
			removeEndpointFiles(socketPath, tokenFile)
		}
	}()
	paneID := "w-" + name
	worker := Worker{
		ID: workspace + "/" + paneID, Name: req.Name, Workspace: workspace, PaneID: paneID,
		ConversationID: paneID, WorkerInstance: instance + ":" + paneID, SessionID: workspace,
		Project: req.Project, Provider: req.Provider, Model: req.Model, Thinking: req.Thinking,
		PermissionMode: req.Launch.Permissions, Role: req.Role, Capabilities: req.Capabilities,
		Status: WorkerReady, Template: req.Template, GWPSocket: socketPath, GWPTokenFile: tokenFile,
		StartedAt: time.Now().UTC(),
	}
	cmd := exec.Command(b.executable(), workerAgentArgs(req, socketPath, tokenFile)...)
	cmd.Dir = req.Project
	cmd.Stderr = nil
	cmd.Stdout = nil
	cmd.Stdin = nil
	cmd.Env = workerEnvironment()
	if err := cmd.Start(); err != nil {
		return Worker{}, fmt.Errorf("swarm: start worker process: %w", err)
	}
	worker.PID = cmd.Process.Pid
	proc := &workerProcess{worker: worker, cmd: cmd, socket: socketPath, token: tokenFile, done: make(chan struct{})}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = cmd.Process.Kill()
		return Worker{}, errors.New("manager: worker backend closed")
	}
	b.processes[worker.ID] = proc
	b.launches[worker.ID] = cloneLaunch(req.Launch)
	b.mu.Unlock()
	go func() {
		err := cmd.Wait()
		b.mu.Lock()
		proc.exited, proc.exitErr = true, err
		b.mu.Unlock()
		close(proc.done)
	}()
	launched, err := b.bindWorker(ctx, worker, req.Launch)
	if err != nil {
		_ = cmd.Process.Kill()
		select {
		case <-proc.done:
		case <-time.After(2 * time.Second):
		}
		b.closePeer(worker.ID)
		b.mu.Lock()
		delete(b.processes, worker.ID)
		delete(b.launches, worker.ID)
		b.mu.Unlock()
		return Worker{}, err
	}
	b.mu.Lock()
	proc.worker = launched
	b.mu.Unlock()
	ok = true
	return launched, nil
}

func (b *Backend) bindWorker(ctx context.Context, worker Worker, launch *manager.WorkerLaunch) (Worker, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		return Worker{}, err
	}
	var hello WorkerHello
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		b.closePeer(worker.ID)
		return Worker{}, fmt.Errorf("manager: worker hello: %w", err)
	}
	if hello.PID <= 0 || hello.PID != worker.PID {
		b.closePeer(worker.ID)
		return Worker{}, errors.New("manager: worker hello does not identify the spawned process")
	}
	if permissions.Canonical(hello.Project) != permissions.Canonical(worker.Project) {
		b.closePeer(worker.ID)
		return Worker{}, errors.New("manager: worker project does not match the requested project")
	}
	if launch != nil {
		data, err := json.Marshal(launch)
		if err != nil {
			b.closePeer(worker.ID)
			return worker, errors.New("swarm: cannot encode worker bootstrap")
		}
		if err := peer.Call(ctx, workerproto.ChannelControl, "worker.configure", data, nil); err != nil {
			b.closePeer(worker.ID)
			return worker, errors.New("swarm: worker bootstrap failed; check the selected provider and endpoint")
		}
		priorPID := hello.PID
		if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil || hello.PID != priorPID {
			b.closePeer(worker.ID)
			return worker, errors.New("swarm: worker identity changed during bootstrap")
		}
		if permissions.Canonical(hello.Project) != permissions.Canonical(worker.Project) {
			b.closePeer(worker.ID)
			return worker, errors.New("swarm: worker project changed during bootstrap")
		}
	}
	worker.Project = hello.Project
	worker.Provider, worker.Model = hello.Provider, hello.Model
	worker.Status = WorkerReady
	if hello.Running {
		worker.Status = manager.WorkerBusy
	}
	worker.PID = hello.PID
	worker.ProviderState, worker.ProviderIssue = "", ""
	if hello.ProviderReady != nil {
		if *hello.ProviderReady {
			worker.ProviderState = manager.ProviderReady
		} else {
			worker.ProviderState = manager.ProviderNotReady
			worker.ProviderIssue = manager.Brief(hello.ProviderIssue, 160)
		}
	}
	return worker, nil
}

func (b *Backend) RefreshWorker(ctx context.Context, worker Worker) (Worker, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Worker{}, errors.New("manager: worker backend closed")
	}
	proc, ok := b.processes[worker.ID]
	var current Worker
	var exited bool
	if ok {
		current, exited = proc.worker, proc.exited
	}
	b.mu.Unlock()
	if !ok || exited {
		return Worker{}, errors.New("manager: worker process is no longer available")
	}
	if worker.WorkerInstance != "" && current.WorkerInstance != worker.WorkerInstance {
		return Worker{}, errors.New("manager: worker instance changed")
	}
	refreshed, err := b.bindWorker(ctx, current, nil)
	if err != nil {
		return Worker{}, err
	}
	b.mu.Lock()
	if p, ok := b.processes[worker.ID]; ok {
		p.worker = refreshed
	}
	b.mu.Unlock()
	return refreshed, nil
}

func (b *Backend) StartWorker(ctx context.Context, worker Worker) (Worker, error) {
	b.mu.Lock()
	owned := b.owner != nil
	proc, ok := b.processes[worker.ID]
	exited := ok && proc.exited
	b.mu.Unlock()
	if owned && worker.Status == WorkerStopped {
		return Worker{}, errors.New("swarm: stopped workers are not restarted; create a new worker")
	}
	if !ok || exited {
		return Worker{}, errors.New("swarm: worker process is no longer available; create a new worker")
	}
	return b.RefreshWorker(ctx, worker)
}

func (b *Backend) StopOwnedWorker(ctx context.Context, worker Worker) error {
	if worker.Workspace == "" || worker.PaneID == "" || worker.WorkerInstance == "" {
		return errors.New("manager: incomplete worker identity for automatic stop")
	}
	b.mu.Lock()
	_, createdHere := b.launches[worker.ID]
	ownerSet := b.owner != nil
	b.mu.Unlock()
	if !createdHere || !ownerSet {
		return errors.New("manager: automatic stop requires this process's worker ownership")
	}
	return b.StopWorker(ctx, worker)
}

func (b *Backend) StopWorker(ctx context.Context, worker Worker) error {
	if worker.GWPSocket == "" || worker.PaneID == "" || worker.GWPTokenFile == "" {
		return errors.New("manager: discovered workers are read-only")
	}
	if worker.Status == WorkerStopped {
		return nil
	}
	b.mu.Lock()
	proc, tracked := b.processes[worker.ID]
	_, createdHere := b.launches[worker.ID]
	ownerSet, ownerID, closed := b.owner != nil, b.ownerID, b.closed
	var current Worker
	var exited bool
	if tracked {
		current, exited = proc.worker, proc.exited
	}
	b.mu.Unlock()
	if closed {
		return errors.New("manager: worker backend closed")
	}
	if !tracked {
		removeEndpointFiles(worker.GWPSocket, worker.GWPTokenFile)
		return nil
	}
	if exited {
		b.releaseStoppedWorker(worker)
		return nil
	}
	if current.WorkerInstance != worker.WorkerInstance {
		return errors.New("swarm: worker instance changed; refusing to stop the worker")
	}
	if createdHere && ownerSet {
		if err := b.stopOwnedProcess(ctx, worker, proc, ownerID); err != nil {
			return err
		}
		b.releaseStoppedWorker(worker)
		return nil
	}
	if err := b.Send(ctx, worker, "worker.cancel", nil); err != nil {
		return fmt.Errorf("manager: worker cancellation not confirmed: %w", err)
	}
	b.closePeer(worker.ID)
	if proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Kill()
	}
	select {
	case <-proc.done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("manager: worker process exit was not confirmed")
	}
	b.releaseStoppedWorker(worker)
	return nil
}

func (b *Backend) stopOwnedProcess(ctx context.Context, worker Worker, proc *workerProcess, ownerID string) error {
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		return err
	}
	var hello WorkerHello
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		return fmt.Errorf("manager: worker process identity could not be verified: %w", err)
	}
	if hello.PID != worker.PID || permissions.Canonical(hello.Project) != permissions.Canonical(worker.Project) {
		return errors.New("manager: worker process identity could not be verified: swarm: worker identity changed")
	}
	if err := b.Send(ctx, worker, "worker.cancel", nil); err != nil {
		return fmt.Errorf("manager: worker cancellation not confirmed: %w", err)
	}
	root := ""
	if ownerID != "" {
		root = golderhome.File(filepath.Join("swarm", ownerID))
	}
	if root != "" {
		if err := manager.RecordShutdownReceipt(root, worker.ID, worker.WorkerInstance, worker.GWPSocket, false); err != nil {
			return fmt.Errorf("manager: worker stopped but its task record could not be saved: %w", err)
		}
	}
	peer, err = b.ensurePeer(ctx, worker)
	if err != nil {
		return err
	}
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.exit", nil, nil); err != nil {
		return fmt.Errorf("worker exit request was not confirmed: %w", err)
	}
	_ = peer.Close()
	b.closePeer(worker.ID)
	confirmed := false
	select {
	case <-proc.done:
		confirmed = true
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
	}
	if !confirmed {
		b.mu.Lock()
		confirmed = proc.exited
		b.mu.Unlock()
	}
	if !confirmed && proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Kill()
		select {
		case <-proc.done:
			confirmed = true
		case <-time.After(2 * time.Second):
		}
	}
	if !confirmed {
		return errors.New("worker process exit was not confirmed")
	}
	if root != "" {
		if err := manager.RecordShutdownReceipt(root, worker.ID, worker.WorkerInstance, worker.GWPSocket, true); err != nil {
			return fmt.Errorf("manager: worker exit record could not be saved: %w", err)
		}
	}
	return nil
}

func (b *Backend) releaseStoppedWorker(worker Worker) {
	b.mu.Lock()
	delete(b.launches, worker.ID)
	delete(b.processes, worker.ID)
	b.mu.Unlock()
	removeEndpointFiles(worker.GWPSocket, worker.GWPTokenFile)
}

func (b *Backend) DestroyWorker(ctx context.Context, worker Worker, force bool) error {
	if err := b.StopWorker(ctx, worker); err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.launches, worker.ID)
	delete(b.processes, worker.ID)
	b.mu.Unlock()
	removeEndpointFiles(worker.GWPSocket, worker.GWPTokenFile)
	return nil
}

func (b *Backend) Send(ctx context.Context, worker Worker, method string, params json.RawMessage) error {
	timeout := 6 * time.Second
	if method == "task.assign" || method == "task.reopen" {
		timeout = 15 * time.Second
	}
	if method == "worker.cancel" {
		timeout = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	peer, err := b.ensurePeer(ctx, worker)
	if err != nil {
		if method == "task.assign" || method == "task.reopen" {
			return &manager.WorkerRejectedError{Err: err}
		}
		return err
	}
	if method == "task.assign" || method == "task.reopen" {
		b.mu.Lock()
		launch := cloneLaunch(b.launches[worker.ID])
		b.mu.Unlock()
		if launch == nil {
			return &manager.WorkerRejectedError{Err: &manager.WorkerProviderUnavailableError{Reason: "worker credential binding is unavailable; create a new worker from this session"}}
		}
		if launch.ResolveAPIKey != nil {
			key := launch.ResolveAPIKey(ctx)
			data, _ := json.Marshal(struct {
				Provider string `json:"provider"`
				APIKey   string `json:"apiKey"`
			}{launch.Provider, key})
			if err := peer.Call(ctx, workerproto.ChannelControl, "worker.credential", data, nil); err != nil {
				b.closePeer(worker.ID)
				return &manager.WorkerRejectedError{Err: errors.New("worker credential refresh failed before dispatch")}
			}
			if key == "" && !launch.PermitsAnonymous() {
				return &manager.WorkerRejectedError{Err: &manager.WorkerProviderUnavailableError{Reason: "selected provider credential is unavailable"}}
			}
		}
	}
	channel := workerproto.ChannelControl
	switch method {
	case "task.assign", "task.reopen", "task.advise", "task.request_evidence", "worker.send":
		channel = workerproto.ChannelTask
	case "worker.question", "manager.answer":
		channel = workerproto.ChannelQA
	}
	if err := peer.Call(ctx, channel, method, params, nil); err != nil {
		b.closePeer(worker.ID)
		var rpcErr *workerproto.RPCError
		if errors.As(err, &rpcErr) {
			return &manager.WorkerRejectedError{Err: err}
		}
		return err
	}
	return nil
}

func (b *Backend) Replay(ctx context.Context, worker Worker, req Subscription) (WorkerReplay, error) {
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

func (b *Backend) ensurePeer(ctx context.Context, worker Worker) (*workerproto.Peer, error) {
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
	peer := workerproto.NewPeer(session, workerproto.HandlerFunc(func(ctx context.Context, channel workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
		return b.handleOwnerControl(ctx, worker, channel, method, raw)
	}))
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

func (b *Backend) handleOwnerControl(ctx context.Context, worker Worker, channel workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
	if channel != workerproto.ChannelControl || (method != "owner.permissions" && method != "owner.schedule") {
		return nil, errors.New("swarm: unsupported owner control request")
	}
	var sub manager.Subscription
	if json.Unmarshal(raw, &sub) != nil || sub.TaskID == "" || sub.Attempt < 1 || sub.WorkerInstance == "" || sub.WorkerInstance != worker.WorkerInstance {
		return nil, errors.New("swarm: owner policy request has the wrong task identity")
	}
	b.mu.Lock()
	launch, closed := cloneLaunch(b.launches[worker.ID]), b.closed
	b.mu.Unlock()
	if closed || launch == nil {
		return nil, errors.New("swarm: owner policy is unavailable")
	}
	if method == "owner.schedule" {
		var request manager.ScheduleRequest
		if json.Unmarshal(raw, &request) != nil || launch.OwnerSchedule == nil {
			return nil, errors.New("swarm: owner scheduler is unavailable")
		}
		if !slices.Contains(launch.AllowedTools, request.Action) {
			return nil, errors.New("swarm: schedule action is not admitted by the owner tool policy")
		}
		return launch.OwnerSchedule(ctx, worker, request)
	}
	mode := launch.Permissions
	if launch.ResolvePermissions != nil {
		mode = launch.ResolvePermissions()
	}
	if _, ok := permissions.Parse(mode); !ok {
		return nil, errors.New("swarm: invalid owner policy")
	}
	return json.Marshal(struct {
		Mode string `json:"mode"`
	}{mode})
}

func (b *Backend) closePeer(id string) {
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

func createWorkerEndpoint() (socketPath, tokenFile, name string, err error) {
	dir := privatepath.RuntimeRoot(os.Getenv)
	if err := privatepath.EnsureDir(dir); err != nil {
		return "", "", "", fmt.Errorf("manager: worker runtime directory: %w", err)
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", "", err
	}
	name = hex.EncodeToString(nonce[:])
	socketPath = filepath.Join(dir, "gw-"+name+".sock")
	home := golderhome.Dir()
	if home == "" {
		return "", "", "", errors.New("manager: worker state directory is unavailable")
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return "", "", "", err
	}
	tokenDir := filepath.Join(home, "swarm", "workers")
	if err := privatepath.EnsureDir(tokenDir); err != nil {
		return "", "", "", err
	}
	tokenFile = filepath.Join(tokenDir, name+".token")
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", err
	}
	f, err := os.OpenFile(tokenFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", "", err
	}
	_, err = f.WriteString(hex.EncodeToString(buf) + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(tokenFile)
		return "", "", "", err
	}
	return socketPath, tokenFile, name, nil
}

func removeEndpointFiles(socket, token string) {
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(socket)
	}
	_ = os.Remove(token)
}

func (b *Backend) executable() string {
	if b.Executable != "" {
		return b.Executable
	}
	if path, err := os.Executable(); err == nil {
		return path
	}
	return "golder"
}

func workerAgentArgs(req CreateWorkerRequest, socketPath, tokenFile string) []string {
	home := golderhome.Dir()
	if home != "" {
		if absolute, err := filepath.Abs(home); err == nil {
			home = absolute
		}
	}
	args := []string{"swarm-worker", "--socket", socketPath, "--token-file", tokenFile, "--project", req.Project, "--home", home}
	if len(req.Capabilities) != 0 {
		args = append(args, "--capabilities", strings.Join(req.Capabilities, ","))
	}
	return args
}

func workerEnvironment() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if isInheritedPaneEnv(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isInheritedPaneEnv(key string) bool {
	return strings.HasPrefix(key, "TUIOS_") || strings.HasPrefix(key, "HERDR_") ||
		key == "GOLDER_WORKSPACE" || key == "GOLDER_HOST_REPORT" ||
		key == "TMUX" || key == "STY" || key == "ZELLIJ" || key == "ZELLIJ_SESSION_NAME"
}

func cloneLaunch(src *manager.WorkerLaunch) *manager.WorkerLaunch {
	if src == nil {
		return nil
	}
	copy := *src
	copy.ProviderEnv = maps.Clone(src.ProviderEnv)
	copy.AllowedTools = slices.Clone(src.AllowedTools)
	return &copy
}
