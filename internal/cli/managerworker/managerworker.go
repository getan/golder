// Package managerworker implements the hidden worker-process mode used by
// golder manager. A worker owns one agent runtime and exposes it over GWP.
package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissionruntime"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/workerproto"
)

// providerReadiness is the worker's local configuration check: can this worker
// build a request at all? It sends no network request, so a transient gateway
// outage still surfaces at dispatch time instead of at startup.
//
// Credential availability must come from Status.Available and never from
// ResolvedValue. An inherited provider environment variable is deliberately
// left ambient — ResolvedValue stays empty and the runtime reads the variable
// itself — so testing the resolved value reports a working environment
// credential as missing.
func providerReadiness(model, baseURL, providerName string, credential launchcfg.CredentialResult) (bool, string) {
	switch {
	case model == "":
		return false, "no model resolved for this worker"
	case baseURL == "" && providerName == "":
		return false, "no provider or base URL configured"
	case providerName == "ollama":
		return true, ""
	case !credential.Status.Available:
		return false, "no credential resolved for provider " + providerName
	}
	return true, ""
}

// Run executes the hidden manager-worker mode. It blocks until the process is
// interrupted or the listener fails.
func Run(ctx context.Context, args []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = io.Discard
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fs := flag.NewFlagSet("manager-worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var socketPath, tokenFile, project, home string
	fs.StringVar(&socketPath, "socket", "", "GWP Unix socket or named-pipe key")
	fs.StringVar(&tokenFile, "token-file", "", "file containing the GWP token")
	fs.StringVar(&project, "project", "", "project directory")
	fs.StringVar(&home, "home", "", "owner's Golder state directory")
	// The workspace daemon consumes these non-secret bootstrap identities; the
	// worker itself does not make liveness decisions from command-line data.
	fs.String("owner-lease", "", "owner lifetime proof")
	fs.String("owner-session", "", "owner conversation")
	fs.String("owner-pipe", "", "daemon bootstrap proof")
	capabilities := fs.String("capabilities", "read,write", "approved worker capabilities")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if socketPath == "" || tokenFile == "" || project == "" || home == "" {
		fmt.Fprintln(stderr, "golder manager-worker: --socket, --token-file, --project and --home are required")
		return 2
	}
	if err := os.Setenv(golderhome.EnvHome, home); err != nil {
		fmt.Fprintln(stderr, "golder manager-worker: cannot select the owner's state directory")
		return 1
	}
	tokenBytes, err := privatepath.ReadFile(tokenFile, 0o600, 256)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		fmt.Fprintln(stderr, "golder manager-worker: empty token")
		return 1
	}

	cfg, cfgErr := config.LoadFileConfig(config.FileConfigPath())
	if cfgErr != nil {
		fmt.Fprintln(stderr, "golder manager-worker: invalid configuration; check config.toml")
		return 1
	}
	// Evidence sent to the manager must actually be redacted. The worker gets
	// its own process redactor (the manager CLI has no reason to install one),
	// configured from the same [redact] table as the main CLI.
	redactMode, err := redact.ParseMode(cfg.Redact.Mode)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	if redactMode == redact.Observe {
		redactMode = redact.Redact
	}
	if redactMode != redact.Off {
		audit := cfg.Redact.Audit
		if audit == "" {
			audit = golderhome.File("redact-audit.jsonl")
		}
		r, rerr := redact.New(redact.Config{Mode: redactMode, Entropy: cfg.Redact.Entropy, Allow: cfg.Redact.Allow, AuditPath: audit})
		if rerr != nil {
			fmt.Fprintln(stderr, "golder manager-worker:", rerr)
			return 1
		}
		r.AddKnown(token)
		for _, entry := range os.Environ() {
			name, value, _ := strings.Cut(entry, "=")
			if strings.HasSuffix(name, "_API_KEY") || strings.HasSuffix(name, "_TOKEN") || strings.HasSuffix(name, "_SECRET") {
				r.AddKnown(value)
			}
		}
		redact.SetDefault(r)
	}
	// A long-lived workspace daemon may carry credentials from a different
	// session. They must not become either the worker's provider identity or
	// ambient secrets inherited by its shell tools.
	if err := scrubInheritedProviderSecrets(); err != nil {
		fmt.Fprintln(stderr, "golder manager-worker: cannot isolate inherited provider credentials")
		return 1
	}

	if _, err := permissionruntime.Initialize(os.Getenv); err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	// The daemon may have unrelated session grants. Start with no inherited
	// process grants; task-scoped grants are installed only after assignment.
	baseGrants := grants.Entries{}
	emptyGrants, err := grants.FromSnapshot(baseGrants)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	grants.SetProcess(emptyGrants)
	w := &worker{
		project: project, token: token, config: cfg,
		writeEnabled: strings.Contains(","+*capabilities+",", ",write,"),
		baseGrants:   baseGrants, providerIssue: "awaiting session bootstrap",
		steering: make(chan agentcore.AgentMessage, 32), pending: make(map[string]chan manager.Question),
		peers: make(map[*workerproto.Peer]struct{}),
		pane:  newPaneFeed(stderr),
		exit:  stop,
	}
	w.runTask = w.runRuntimeTask

	listener, err := workerproto.Listen(socketPath)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	defer listener.Close()
	stopAccept := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stopAccept()
	defer func() {
		// Let attempt cleanup run before exiting the process on shutdown.
		w.mu.Lock()
		w.stopping = true
		cancel, done := w.cancel, w.runDone
		w.mu.Unlock()
		if cancel != nil {
			cancel()
			select {
			case <-done:
			case <-time.After(workerStopBudget):
				fmt.Fprintln(stderr, "golder manager-worker: shutdown could not confirm task cleanup")
			}
		}
		w.closeEnvironment()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			fmt.Fprintln(stderr, "golder manager-worker:", err)
			return 1
		}
		go w.serveConn(conn)
	}
}

type worker struct {
	env          run.Env
	config       config.FileConfig
	tools        []agentcore.AgentTool
	baseGrants   grants.Entries
	model        string
	thinking     string
	project      string
	token        string
	writeEnabled bool
	// providerReady is the local configuration check reported in worker.hello.
	// providerIssue explains a false value to the manager.
	providerReady  bool
	providerIssue  string
	allowAnonymous bool
	configured     bool
	configuring    bool
	// pane is the operator's live view of this worker's body text. It is nil
	// when the worker was not started behind a terminal, and every method on a
	// nil feed is a no-op.
	pane *paneFeed

	mu           sync.Mutex
	peers        map[*workerproto.Peer]struct{}
	ownerPeer    *workerproto.Peer
	current      manager.Task
	running      bool
	stopping     bool
	exitArmed    bool
	runDone      chan struct{}
	cancel       context.CancelFunc
	cleanupErr   error
	messages     agentcore.MessageList
	pending      map[string]chan manager.Question
	events       []manager.WorkerEvent
	critical     []manager.WorkerEvent
	settlement   *manager.WorkerEvent // published with the transition to idle
	progress     manager.TaskProgress
	activeTools  map[string]manager.ToolExecutionProgress
	lastStreamAt time.Time
	seq          uint64
	steering     chan agentcore.AgentMessage
	questionID   atomic.Uint64
	submitReview atomic.Bool
	runTask      func(context.Context, manager.Task, bool)
	exit         context.CancelFunc
}

func (w *worker) serveConn(conn net.Conn) {
	session, err := workerproto.NewServerSessionWithToken(conn, w.token)
	if err != nil {
		_ = conn.Close()
		return
	}
	var peer *workerproto.Peer
	peer = workerproto.NewPeer(session, workerproto.HandlerFunc(func(ctx context.Context, channel workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
		return w.handleFromPeer(ctx, peer, channel, method, params)
	}))
	w.mu.Lock()
	w.peers[peer] = struct{}{}
	w.mu.Unlock()
	peer.Serve()
	_ = peer.Close()
	w.mu.Lock()
	delete(w.peers, peer)
	if w.ownerPeer == peer {
		w.ownerPeer = nil
	}
	w.mu.Unlock()
}

func (w *worker) handle(ctx context.Context, channel workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
	return w.handleFromPeer(ctx, nil, channel, method, params)
}

func (w *worker) handleFromPeer(ctx context.Context, peer *workerproto.Peer, channel workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
	switch method {
	case "ping":
		return json.RawMessage(`{"pong":true}`), nil
	case "worker.configure":
		if channel != workerproto.ChannelControl {
			return nil, errors.New("manager-worker: bootstrap requires the control channel")
		}
		if err := w.configure(params); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"configured":true}`), nil
	case "worker.credential":
		if channel != workerproto.ChannelControl {
			return nil, errors.New("manager-worker: credential refresh requires the control channel")
		}
		if err := w.updateCredential(params); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"updated":true}`), nil
	case "worker.subscribe":
		if peer != nil {
			var sub manager.Subscription
			if json.Unmarshal(params, &sub) == nil {
				w.mu.Lock()
				if w.matches(sub.TaskID, sub.Attempt, sub.WorkerInstance) {
					w.ownerPeer = peer
				}
				w.mu.Unlock()
			}
		}
		return w.subscribe(params)
	case "worker.cancel":
		w.mu.Lock()
		w.stopping = true
		cancel, done := w.cancel, w.runDone
		w.mu.Unlock()
		if cancel != nil {
			cancel()
			select {
			case <-done:
			case <-time.After(workerStopBudget):
				return nil, errors.New("manager-worker: run has not stopped")
			}
		}
		w.mu.Lock()
		cleanupErr := w.cleanupErr
		w.mu.Unlock()
		if cleanupErr != nil {
			return nil, fmt.Errorf("manager-worker: task cleanup was not confirmed: %w", cleanupErr)
		}
		return json.RawMessage(`{"stopped":true}`), nil
	case "worker.exit":
		if channel != workerproto.ChannelControl {
			return nil, errors.New("manager-worker: exit requires the control channel")
		}
		w.mu.Lock()
		ready, exit := w.stopping && !w.running && w.cleanupErr == nil && !w.exitArmed, w.exit
		if ready && exit != nil && peer != nil {
			w.exitArmed = true
		}
		w.mu.Unlock()
		if !ready || exit == nil || peer == nil {
			return nil, errors.New("manager-worker: task cleanup has not been confirmed")
		}
		// Keep the process alive until the authenticated caller receives this
		// acknowledgement and closes the connection. Closing the listener first
		// could race the response and leave the stop outcome unknown.
		go func() { <-peer.Done(); exit() }()
		return json.RawMessage(`{"exiting":true}`), nil
	case "worker.hello":
		w.mu.Lock()
		defer w.mu.Unlock()
		return json.Marshal(manager.WorkerHello{PID: os.Getpid(), PaneID: os.Getenv("TUIOS_PANE_ID"),
			Project: w.project, Provider: w.env.ProviderName, Model: w.model,
			Running: w.running, ProviderReady: &w.providerReady, ProviderIssue: w.providerIssue})
	case "worker.status":
		w.mu.Lock()
		status := struct {
			PID     int    `json:"pid"`
			Running bool   `json:"running"`
			TaskID  string `json:"taskId,omitempty"`
		}{PID: os.Getpid(), Running: w.running, TaskID: w.current.ID}
		w.mu.Unlock()
		return json.Marshal(status)
	case "task.assign", "task.reopen":
		var task manager.Task
		if err := json.Unmarshal(params, &task); err != nil {
			return nil, err
		}
		if task.ID == "" {
			return nil, errors.New("manager-worker: task id is required")
		}
		w.mu.Lock()
		if !w.providerReady {
			w.mu.Unlock()
			return nil, errors.New("manager-worker: provider not ready: " + w.providerIssue)
		}
		if w.running || w.stopping {
			w.mu.Unlock()
			return nil, errors.New("manager-worker: busy")
		}
		if w.current.ID == task.ID && w.current.Attempt >= task.Attempt {
			w.mu.Unlock()
			return nil, errors.New("manager-worker: attempt already accepted")
		}
		if task.WriteScope.Mode == "write" && !w.writeEnabled {
			w.mu.Unlock()
			return nil, errors.New("manager-worker: template does not permit writing")
		}
		if err := validateWriteScope(task.WriteScope, w.project); err != nil {
			w.mu.Unlock()
			return nil, err
		}
		var runCtx context.Context
		var cancel context.CancelFunc
		if task.WriteScope.Mode == "write" {
			runCtx, cancel = context.WithDeadline(context.Background(), task.WriteScope.LeaseExpiresAt)
		} else {
			runCtx, cancel = context.WithCancel(context.Background())
		}
		if w.current.ID != task.ID {
			w.messages = nil
		}
		w.events, w.critical, w.seq = nil, nil, 0
		w.settlement = nil
		w.cleanupErr = nil
		w.progress = manager.TaskProgress{}
		w.activeTools = nil
		w.lastStreamAt = time.Time{}
		w.submitReview.Store(false)
		w.drainSteering()
		w.cancel = cancel
		done := make(chan struct{})
		w.runDone = done
		w.running = true
		w.current = task
		w.ownerPeer = peer
		w.mu.Unlock()
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					w.failTask(context.Background(), task, fmt.Sprintf("worker panic: %v", rec))
				}
				w.mu.Lock()
				w.running = false
				w.cancel = nil
				w.ownerPeer = nil
				if result := w.settlement; result != nil {
					w.recordEventLocked(result.Method, result.Params)
					w.settlement = nil
				}
				close(done)
				w.mu.Unlock()
			}()
			defer cancel()
			headerName := strings.TrimSpace(task.WorkerName)
			if headerName == "" {
				headerName = task.Assignee
			}
			w.pane.taskStart(headerName)
			w.runTask(runCtx, task, method == "task.reopen")
		}()
		return json.RawMessage(`{"accepted":true}`), nil
	case "worker.question":
		var question manager.TaskQuestion
		if err := json.Unmarshal(params, &question); err != nil {
			return nil, err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.matches(question.TaskID, question.Attempt, question.WorkerInstance) {
			return nil, errors.New("manager-worker: question does not match the active run")
		}
		// Carry the id so the worker can answer through manager_answer instead of
		// leaving the manager's question open forever.
		return nil, w.enqueueSteering(agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(
			fmt.Sprintf("Manager question %s: %s", question.ID, question.Body),
		)}))
	case "manager.answer":
		var question manager.TaskQuestion
		if err := json.Unmarshal(params, &question); err != nil {
			return nil, err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.matches(question.TaskID, question.Attempt, question.WorkerInstance) {
			return nil, errors.New("manager-worker: answer does not match the active run")
		}
		waiting := w.pending[question.ID]
		if waiting != nil {
			delete(w.pending, question.ID)
		}
		if waiting != nil {
			select {
			case waiting <- question.Question:
			default:
			}
		} else {
			if question.Blocking {
				return nil, errors.New("manager-worker: question is no longer waiting")
			}
			return nil, w.enqueueSteering(agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("Manager answer: " + question.Answer)}))
		}
		return nil, nil
	case "task.advise", "task.request_evidence", "worker.send", "board.notify":
		var msg manager.TaskMessage
		if err := json.Unmarshal(params, &msg); err != nil {
			return nil, err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.matches(msg.TaskID, msg.Attempt, msg.WorkerInstance) || len(msg.Body) > 4096 {
			return nil, errors.New("manager-worker: message does not match the active run or exceeds the size limit")
		}
		return nil, w.enqueueSteering(agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(method + ": " + msg.Body)}))
	default:
		return nil, fmt.Errorf("manager-worker: unknown method %q", method)
	}
}

// matches requires the worker lock.
func (w *worker) matches(taskID string, attempt int, instance string) bool {
	return w.running && taskID != "" && taskID == w.current.ID && attempt == w.current.Attempt && instance == w.current.WorkerInstance
}

func (w *worker) enqueueSteering(message agentcore.AgentMessage) error {
	select {
	case w.steering <- message:
		return nil
	default:
		return errors.New("manager-worker: steering queue is full")
	}
}

func (w *worker) currentTask() manager.Task {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

func (w *worker) runRuntimeTask(ctx context.Context, task manager.Task, reopen bool) {
	prompt := task.Goal
	if task.WorkspaceNote != "" {
		prompt += task.WorkspaceNote
	}
	if (reopen || task.Attempt > 1) && len(task.Review.Comments) > 0 {
		prompt += "\n\nManager review comments:\n- " + strings.Join(task.Review.Comments, "\n- ")
	}
	if reopen || task.Attempt > 1 {
		for _, advice := range task.Advice {
			prompt += "\nManager " + advice.Kind + ": " + advice.Body
		}
		if len(task.Review.RequestedEvidence) > 0 {
			prompt += "\nRequested evidence: " + strings.Join(task.Review.RequestedEvidence, "; ")
		}
	}
	if len(task.BoardNotes) > 0 {
		prompt += "\n\nShared swarm board mentions for you:\n" + strings.Join(task.BoardNotes, "\n")
	}
	w.mu.Lock()
	w.messages = append(w.messages, agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(prompt)}))
	messages := append(agentcore.MessageList(nil), w.messages...)
	w.mu.Unlock()
	tools := attemptTools(w.tools, w.project, task.WriteScope)
	agentCtx := &agentcore.AgentContext{SystemPrompt: w.env.SysPrompt + "\n\n" + workerToolPrompt, Messages: messages, Tools: tools}

	thinking, err := run.ResolveThinkingLevel(w.thinking)
	if err != nil {
		w.failTask(ctx, task, err.Error())
		return
	}
	creds := w.env.Credentials
	trustMgr, err := w.applyTaskPathGrants(task)
	if err != nil {
		w.failTask(ctx, task, err.Error())
		return
	}
	perms := w.env.Permissions
	if perms == nil {
		perms = permissions.New(permissions.Ask)
	}
	if len(task.PathGrants) > 0 || perms.Mode() == permissions.FullAccess {
		// Manager path grants are an explicit boundary. Anything outside them
		// must wait for the operator instead of being auto-approved by the reviewer.
		previousMode := perms.Mode()
		perms.Set(permissions.Ask)
		defer perms.Set(previousMode)
	}
	run.WirePermissionState(tools, perms)
	agenttool.ConfigureBrowserSession(tools, fmt.Sprintf("manager-worker-%s-%d", task.ID, task.Attempt))
	cleanupAttempt := sync.OnceValue(func() error {
		run.KillShellSessions(tools)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerCleanupBudget)
		defer cancel()
		return agenttool.CloseTaskPanes(cleanup, tools)
	})
	defer func() { // also record the cleanup result if the run panics
		err := cleanupAttempt()
		w.mu.Lock()
		w.cleanupErr = err
		w.mu.Unlock()
	}()
	runCfg := run.NewConfig(w.model, w.env.ProviderName, thinking, w.env.Provider, creds, run.ToolRegistry(tools), run.TodoReminders(tools), nil, w.env.Budget)
	runCfg.ContextWindow = cli.ResolveContextWindow(w.env.ProviderName, w.model)
	// A worker is not a resumable golder session; scope its checkpoint keys to
	// the task so it can never collide with a real session id.
	runCfg.SessionID = "manager-worker-" + task.ID
	runCfg.GetSteeringMessages = func(context.Context) []agentcore.AgentMessage {
		return w.drainSteering()
	}
	var needsOperator, ownerPolicyBlocked atomic.Bool
	runCfg.ShouldStopAfterTurn = func(context.Context, *agentcore.AgentContext) bool {
		return w.submitReview.Load() || needsOperator.Load()
	}
	w.env.ReviewNotes.Set(func(note judge.Note) {
		if note.Kind == judge.NoteBlockedNoPrompt || note.Kind == judge.NoteBoundaryNoPrompt {
			needsOperator.Store(true)
		}
	})
	defer w.env.ReviewNotes.Set(nil)
	gates := run.NewGates(run.GatesOpts{
		Cwd: w.project, Trust: trustMgr, Perms: perms, Notes: w.env.ReviewNotes,
		Sandboxed: run.SandboxGate(),
		Classifier: func() judge.Classifier {
			return run.NewReviewer(w.model, w.env.ProviderName, w.env.Provider, creds, runCfg.SessionID, w.project, run.Trusted(w.project))
		},
	})
	scopedGate := scopeGateForTask(task, w.project, gates.Chain())
	initialMode := perms.Mode()
	var policyMu sync.Mutex
	gate := func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		// Serialize the owner-policy check and the normal gate, so parallel
		// calls cannot restore an older, more permissive mode out of order.
		policyMu.Lock()
		defer policyMu.Unlock()
		if needsOperator.Load() {
			content := agentcore.ContentList{agentcore.NewTextContent("The worker is already waiting for a person.")}
			return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
		}
		if err := w.checkOwnerPermission(ctx, task, initialMode); err != nil {
			ownerPolicyBlocked.Store(true)
			needsOperator.Store(true)
			content := agentcore.ContentList{agentcore.NewTextContent("The owner session is unavailable or its permissions became stricter; this worker must pause.")}
			return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
		}
		if call.RequireOperatorConfirmation || needsOperator.Load() {
			needsOperator.Store(true)
			content := agentcore.ContentList{agentcore.NewTextContent("This call requires a person; an unattended worker cannot approve it.")}
			return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
		}
		decision := scopedGate(ctx, call)
		if len(task.PathGrants) > 0 && decision != nil && decision.Block && decision.Content != nil {
			text := agentcore.ContentToText(*decision.Content)
			if strings.Contains(text, "not trusted") || strings.Contains(text, "no manager write grant") {
				needsOperator.Store(true)
			}
		}
		return decision
	}
	// Project hooks and managed extensions can execute arbitrary code outside
	// the task's lease. Use the ordinary consent gate, but no executable hooks.
	gates.InstallWith(&runCfg, gate, nil, run.HookDeps{})

	runID := fmt.Sprintf("run-%d", time.Now().UnixNano())
	stream := runtime.StartRun(ctx, agentCtx, runCfg)
	last, runErr := runtime.DrainStream(ctx, stream, runtime.StreamHandler{OnEvent: func(event agentcore.AgentEvent) {
		if end, ok := event.(agentcore.ToolExecutionEndEvent); ok && end.ToolName == "browser" {
			details, _ := end.Result.Details.(map[string]any)
			if wait, _ := details["browser_wait"].(bool); wait {
				needsOperator.Store(true)
			}
		}
		w.pane.event(event)
		w.reportEvent(ctx, task, runID, event)
	}})
	w.mu.Lock()
	w.messages = agentCtx.Messages
	w.mu.Unlock()
	cleanupErr := cleanupAttempt()
	if needsOperator.Load() || errors.Is(cleanupErr, agenttool.ErrTaskBrowserPaused) {
		reason := "operator_required"
		if ownerPolicyBlocked.Load() {
			reason = "owner_policy_changed_or_unavailable"
		}
		if cleanupErr != nil {
			reason += ": " + workerText(cleanupErr.Error(), 140)
		}
		payload, _ := json.Marshal(struct {
			manager.Subscription
			Reason string `json:"reason"`
		}{manager.Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}, reason})
		_ = w.notify(ctx, workerproto.ChannelEvents, "task.blocked", payload)
		return
	}
	if cleanupErr != nil {
		w.failTask(ctx, task, "worker pane cleanup incomplete: "+cleanupErr.Error())
		return
	}
	if runErr != nil {
		w.failTask(ctx, task, runErr.Error())
		return
	}
	if last != nil && (last.StopReason == agentcore.StopReasonError || last.StopReason == agentcore.StopReasonAborted) {
		reason := last.ErrorMessage
		if reason == "" {
			reason = last.StopReason
		}
		w.failTask(ctx, task, reason)
		return
	}
	text := ""
	if last != nil {
		text = agentcore.ContentToText(last.Content)
	}
	redactor := redact.Default()
	if redactor == nil {
		// Without a redactor this process cannot honestly mark evidence as
		// redacted; send no evidence rather than leak the raw answer.
		w.finishTask(ctx, task)
		return
	}
	summary := truncateRunes(redactor.Text(redact.SeamAssistant, "", text), 4000)
	if summary != "" {
		payload, _ := json.Marshal(manager.EvidenceRequest{
			TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
			Evidence: manager.Evidence{Kind: "agent_summary", Summary: summary, Source: "agent", Redacted: true},
		})
		_ = w.notify(ctx, workerproto.ChannelEvidence, "task.evidence", payload)
	}
	w.finishTask(ctx, task)
}

func (w *worker) finishTask(ctx context.Context, task manager.Task) {
	payload, _ := json.Marshal(struct {
		TaskID         string `json:"taskId"`
		Attempt        int    `json:"attempt"`
		WorkerInstance string `json:"workerInstance"`
	}{task.ID, task.Attempt, task.WorkerInstance})
	_ = w.notify(ctx, workerproto.ChannelEvents, "task.review", payload)
}

func (w *worker) reportEvent(ctx context.Context, task manager.Task, runID string, event agentcore.AgentEvent) {
	now := time.Now().UTC()
	progress := manager.TaskProgress{}
	switch e := event.(type) {
	case agentcore.TurnStartEvent:
		progress.Step = "Thinking"
		w.mu.Lock()
		progress.ActiveToolsSet = true
		progress.ActiveTools, progress.ActiveTool, progress.ActiveToolID, progress.ToolStartedAt = w.snapshotActiveToolsLocked()
		w.mu.Unlock()
	case agentcore.ToolExecutionStartEvent:
		key := activeToolKey(e.ToolCallID, e.ToolName)
		w.mu.Lock()
		if w.activeTools == nil {
			w.activeTools = make(map[string]manager.ToolExecutionProgress)
		}
		w.activeTools[key] = manager.ToolExecutionProgress{
			CallID: e.ToolCallID, Name: e.ToolName, StartedAt: now, LastProgressAt: now,
		}
		progress.ActiveToolsSet = true
		progress.ActiveTools, progress.ActiveTool, progress.ActiveToolID, progress.ToolStartedAt = w.snapshotActiveToolsLocked()
		w.mu.Unlock()
		progress.Step = "Running " + e.ToolName
		progress.LastTool = e.ToolName
	case agentcore.ToolExecutionUpdateEvent:
		key := activeToolKey(e.ToolCallID, e.ToolName)
		w.mu.Lock()
		if w.activeTools == nil {
			w.activeTools = make(map[string]manager.ToolExecutionProgress)
		}
		tool, ok := w.activeTools[key]
		if !ok {
			tool = manager.ToolExecutionProgress{CallID: e.ToolCallID, Name: e.ToolName, StartedAt: now}
		}
		if tool.Name == "" {
			tool.Name = e.ToolName
		}
		tool.LastProgressAt = now
		w.activeTools[key] = tool
		progress.ActiveToolsSet = true
		progress.ActiveTools, progress.ActiveTool, progress.ActiveToolID, progress.ToolStartedAt = w.snapshotActiveToolsLocked()
		w.mu.Unlock()
		progress.Step = "Running " + e.ToolName
		progress.LastTool = e.ToolName
	case agentcore.MessageUpdateEvent:
		w.mu.Lock()
		if !w.lastStreamAt.IsZero() && now.Sub(w.lastStreamAt) < 2*time.Second {
			w.mu.Unlock()
			return
		}
		w.lastStreamAt = now
		w.mu.Unlock()
		progress.Step = "Streaming"
	case agentcore.MessageEndEvent:
		// Publish completed answer text only: scanning incomplete deltas can
		// expose a credential prefix before the full secret can be recognized.
		var text string
		var usage *agentcore.Usage
		assistant := false
		switch message := e.Message.(type) {
		case agentcore.AssistantMessage:
			text = agentcore.ContentToText(message.Content)
			usage = message.Usage
			assistant = true
		case *agentcore.AssistantMessage:
			if message != nil {
				text = agentcore.ContentToText(message.Content)
				usage = message.Usage
				assistant = true
			}
		}
		if assistant {
			w.mu.Lock()
			progress.Usage = w.progress.Usage
			w.mu.Unlock()
			progress.Usage.Record(usage)
		}
		if redact.Default() != nil && strings.TrimSpace(text) != "" {
			progress.OutputTail = workerOutput(text, 2000)
		}
		if progress.OutputTail == "" && !assistant {
			return
		}
	case agentcore.ToolExecutionEndEvent:
		key := activeToolKey(e.ToolCallID, e.ToolName)
		w.mu.Lock()
		delete(w.activeTools, key)
		progress.ActiveToolsSet = true
		progress.ActiveTools, progress.ActiveTool, progress.ActiveToolID, progress.ToolStartedAt = w.snapshotActiveToolsLocked()
		previousFiles := append([]manager.FileChange(nil), w.progress.FilesChanged...)
		w.mu.Unlock()
		progress.LastTool = e.ToolName
		if progress.ActiveTool != "" {
			progress.Step = "Running " + progress.ActiveTool
		} else {
			progress.Step = "Thinking"
		}
		if e.ToolName == "apply_patch" && !e.IsError && redact.Default() != nil {
			data, err := json.Marshal(e.Result.Details)
			var detail struct {
				Files []string `json:"files"`
			}
			if err == nil && json.Unmarshal(data, &detail) == nil {
				progress.FilesChanged = previousFiles
				for _, name := range detail.Files {
					name = workerText(name, 160)
					if len(progress.FilesChanged) >= 32 {
						break
					}
					found := false
					for _, file := range progress.FilesChanged {
						found = found || file.Path == name
					}
					if !found {
						progress.FilesChanged = append(progress.FilesChanged, manager.FileChange{Path: name, Source: "apply_patch", Confidence: 1})
					}
				}
			}
		}
	case agentcore.ContextUsageEvent:
		progress.Tokens = e.Tokens
		progress.Usage.ContextTokens = e.Tokens
		progress.Usage.ContextWindow = e.Window
	default:
		return
	}
	progress.LastProgressAt = now
	payload, _ := json.Marshal(manager.ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, RunID: runID, Progress: progress})
	_ = w.notify(ctx, workerproto.ChannelEvents, "task.progress", payload)
}

func activeToolKey(callID, name string) string {
	if callID != "" {
		return callID
	}
	return name
}

func (w *worker) snapshotActiveToolsLocked() (map[string]manager.ToolExecutionProgress, string, string, time.Time) {
	if len(w.activeTools) == 0 {
		return nil, "", "", time.Time{}
	}
	out := maps.Clone(w.activeTools)
	var primary manager.ToolExecutionProgress
	found := false
	for _, tool := range out {
		if !found || tool.StartedAt.Before(primary.StartedAt) ||
			tool.StartedAt.Equal(primary.StartedAt) && tool.CallID < primary.CallID {
			primary, found = tool, true
		}
	}
	return out, primary.Name, primary.CallID, primary.StartedAt
}

func (w *worker) failTask(ctx context.Context, task manager.Task, reason string) {
	payload, _ := json.Marshal(struct {
		TaskID         string `json:"taskId"`
		Attempt        int    `json:"attempt"`
		WorkerInstance string `json:"workerInstance"`
		Reason         string `json:"reason"`
	}{task.ID, task.Attempt, task.WorkerInstance, workerText(reason, 160)})
	_ = w.notify(ctx, workerproto.ChannelEvents, "task.failed", payload)
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}
