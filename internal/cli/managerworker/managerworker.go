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
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/workerproto"
)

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
	var socketPath, tokenFile, project, providerName, model, thinking string
	fs.StringVar(&socketPath, "socket", "", "GWP Unix socket or named-pipe key")
	fs.StringVar(&tokenFile, "token-file", "", "file containing the GWP token")
	fs.StringVar(&project, "project", "", "project directory")
	fs.StringVar(&providerName, "provider", "", "provider name")
	fs.StringVar(&model, "model", "", "model")
	fs.StringVar(&thinking, "thinking-level", "", "thinking level")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if socketPath == "" || tokenFile == "" || project == "" {
		fmt.Fprintln(stderr, "golder manager-worker: --socket, --token-file and --project are required")
		return 2
	}
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		fmt.Fprintln(stderr, "golder manager-worker: empty token")
		return 1
	}

	// Resolve the launch tuple the same way the main CLI does: explicit flags,
	// then config.toml, then the provider's declared default model. A worker is
	// a normal golder run, so it must not start on an empty model just because
	// the manager passed no --model.
	cfg, cfgErr := config.LoadFileConfig(config.FileConfigPath())
	if cfgErr != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", cfgErr)
	}
	if providerName == "" {
		providerName = cfg.Provider
	}
	if model == "" {
		model = cfg.Model
	}
	if thinking == "" {
		thinking = cfg.ThinkingLevel
	}
	if model == "" {
		if spec, ok := provider.LookupProviderSpec(providerName); ok {
			model = spec.DefaultModel
		}
	}
	model = provider.CanonicalizeModel(model)
	credential := launchcfg.ResolveCredential(providerName, cfg.APIKey, cfg.Credential)
	for _, warning := range credential.Warnings {
		fmt.Fprintf(stderr, "golder manager-worker: %s\n", warning)
	}
	// Evidence sent to the manager must actually be redacted. The worker gets
	// its own process redactor (the manager CLI has no reason to install one),
	// configured from the same [redact] table as the main CLI.
	redactMode, err := redact.ParseMode(cfg.Redact.Mode)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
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
		if key := credential.ResolvedValue(); key != "" {
			r.AddKnown(key)
		}
		redact.SetDefault(r)
	}

	env, err := run.SetupEnv(model, cfg.BaseURL, cfg.Protocol, providerName, credential.ResolvedValue(), false, false, "", nil, true, run.ToolPolicy{}, run.SetupOptions{Cwd: project, NoTuios: true})
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	if env.Extensions != nil {
		defer env.Extensions.Close()
	}
	if env.Memory != nil {
		defer env.Memory.Close()
	}
	defer run.KillShellSessions(env.Tools)

	w := &worker{
		env: env, model: model, thinking: thinking, project: project, token: token,
		steering: make(chan agentcore.AgentMessage, 32), pending: make(map[string]chan manager.Question),
		peers: make(map[*workerproto.Peer]struct{}),
	}
	w.tools = append(w.env.Tools, &managerAskTool{worker: w}, &managerExplainTool{worker: w}, &managerAnswerTool{worker: w})
	w.env.Tools = w.tools
	w.runTask = w.runRuntimeTask

	listener, err := workerproto.Listen(socketPath)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager-worker:", err)
		return 1
	}
	defer listener.Close()
	go func() {
		<-ctx.Done()
		_ = listener.Close()
		// A worker outlives one manager command, but not its own process being
		// asked to stop: cancel the run in flight so a shutdown does not leave an
		// agent burning tokens after the pane is gone.
		w.mu.Lock()
		cancel := w.cancel
		w.mu.Unlock()
		if cancel != nil {
			cancel()
		}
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

type pendingEvent struct {
	channel workerproto.Channel
	method  string
	params  json.RawMessage
}

type worker struct {
	env      run.Env
	tools    []agentcore.AgentTool
	model    string
	thinking string
	project  string
	token    string

	mu         sync.Mutex
	peers      map[*workerproto.Peer]struct{}
	current    manager.Task
	running    bool
	cancel     context.CancelFunc
	messages   agentcore.MessageList
	pending    map[string]chan manager.Question
	events     []pendingEvent
	steering   chan agentcore.AgentMessage
	questionID atomic.Uint64
	runTask    func(context.Context, manager.Task, bool)
}

func (w *worker) serveConn(conn net.Conn) {
	session, err := workerproto.NewServerSessionWithToken(conn, w.token)
	if err != nil {
		_ = conn.Close()
		return
	}
	peer := workerproto.NewPeer(session, workerproto.HandlerFunc(func(ctx context.Context, channel workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
		return w.handle(ctx, channel, method, params)
	}))
	w.mu.Lock()
	w.peers[peer] = struct{}{}
	events := w.events
	w.events = nil
	w.mu.Unlock()
	go peer.Serve()
	go func() {
		<-peer.Done()
		w.mu.Lock()
		delete(w.peers, peer)
		w.mu.Unlock()
	}()
	for _, event := range events {
		if err := peer.Notify(context.Background(), event.channel, event.method, event.params); err != nil {
			w.mu.Lock()
			w.bufferEventLocked(event.channel, event.method, event.params)
			w.mu.Unlock()
			break
		}
	}
}

func (w *worker) handle(ctx context.Context, _ workerproto.Channel, method string, params json.RawMessage) (json.RawMessage, error) {
	switch method {
	case "ping":
		return json.RawMessage(`{"pong":true}`), nil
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
		if w.running {
			w.mu.Unlock()
			return nil, errors.New("manager-worker: busy")
		}
		runCtx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		w.running = true
		w.current = task
		w.mu.Unlock()
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					w.failTask(context.Background(), task, fmt.Sprintf("worker panic: %v", rec))
				}
				w.mu.Lock()
				w.running = false
				w.cancel = nil
				w.mu.Unlock()
			}()
			defer cancel()
			w.runTask(runCtx, task, method == "task.reopen")
		}()
		return json.RawMessage(`{"accepted":true}`), nil
	case "worker.question":
		var question manager.Question
		if err := json.Unmarshal(params, &question); err != nil {
			return nil, err
		}
		w.mu.Lock()
		ready := w.running && w.current.ID != ""
		w.mu.Unlock()
		if !ready {
			return nil, errors.New("manager-worker: worker is not running")
		}
		// Carry the id so the worker can answer through manager_answer instead of
		// leaving the manager's question open forever.
		w.enqueueSteering(agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(
			fmt.Sprintf("Manager question %s: %s", question.ID, question.Body),
		)}))
		return nil, nil
	case "manager.answer":
		var question manager.Question
		if err := json.Unmarshal(params, &question); err != nil {
			return nil, err
		}
		w.mu.Lock()
		waiting := w.pending[question.ID]
		if waiting != nil {
			delete(w.pending, question.ID)
		}
		w.mu.Unlock()
		if waiting != nil {
			select {
			case waiting <- question:
			default:
			}
		} else {
			w.enqueueSteering(agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("Manager answer: " + question.Answer)}))
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("manager-worker: unknown method %q", method)
	}
}

func (w *worker) enqueueSteering(message agentcore.AgentMessage) {
	select {
	case w.steering <- message:
	default:
	}
}

func (w *worker) notify(ctx context.Context, channel workerproto.Channel, method string, params json.RawMessage) error {
	// Several manager commands may be attached at once: assign --wait holds a
	// connection for the whole task, while `manager answer`/`manager sync` opens
	// their own. Broadcast, and only buffer when nobody is attached (or every
	// send failed), so a later sync drains instead of losing the event.
	w.mu.Lock()
	peers := make([]*workerproto.Peer, 0, len(w.peers))
	for peer := range w.peers {
		peers = append(peers, peer)
	}
	if len(peers) == 0 {
		w.bufferEventLocked(channel, method, params)
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	sent := 0
	for _, peer := range peers {
		if err := peer.Notify(ctx, channel, method, params); err == nil {
			sent++
		}
	}
	if sent == 0 {
		w.mu.Lock()
		w.bufferEventLocked(channel, method, params)
		w.mu.Unlock()
	}
	return nil
}

func (w *worker) bufferEventLocked(channel workerproto.Channel, method string, params json.RawMessage) {
	if len(w.events) >= 512 {
		return
	}
	w.events = append(w.events, pendingEvent{channel: channel, method: method, params: append(json.RawMessage(nil), params...)})
}

func (w *worker) currentTask() manager.Task {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

func (w *worker) runRuntimeTask(ctx context.Context, task manager.Task, reopen bool) {
	prompt := task.Goal
	if reopen && len(task.Review.Comments) > 0 {
		prompt += "\n\nManager review comments:\n- " + strings.Join(task.Review.Comments, "\n- ")
	}
	w.mu.Lock()
	w.messages = append(w.messages, agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(prompt)}))
	messages := append(agentcore.MessageList(nil), w.messages...)
	w.mu.Unlock()
	agentCtx := &agentcore.AgentContext{SystemPrompt: w.env.SysPrompt, Messages: messages, Tools: w.tools}

	thinking, err := run.ResolveThinkingLevel(w.thinking)
	if err != nil {
		w.failTask(ctx, task, err.Error())
		return
	}
	creds := w.env.Credentials
	runCfg := run.NewConfig(w.model, w.env.ProviderName, thinking, w.env.Provider, creds, run.ToolRegistry(w.tools), run.TodoReminders(w.tools), w.env.Schedule, w.env.Budget)
	runCfg.ContextWindow = cli.ResolveContextWindow(w.env.ProviderName, w.model)
	// A worker is not a resumable golder session; scope its checkpoint keys to
	// the task so it can never collide with a real session id.
	runCfg.SessionID = "manager-worker-" + task.ID
	run.InstallExtensions(&runCfg, w.env.Extensions, w.env.Prompt)
	run.ConfigureMemoryScopes(w.tools, w.project, runCfg.SessionID)
	runCfg.GetSteeringMessages = func(context.Context) []agentcore.AgentMessage {
		var out []agentcore.AgentMessage
		for {
			select {
			case message := <-w.steering:
				out = append(out, message)
			default:
				return out
			}
		}
	}
	gates := run.NewGates(run.GatesOpts{
		Cwd: w.project, Perms: w.env.Permissions, Notes: w.env.ReviewNotes,
		Sandboxed: run.SandboxGate(),
		Classifier: func() judge.Classifier {
			return run.NewReviewer(w.model, w.env.ProviderName, w.env.Provider, creds, runCfg.SessionID, w.project, run.Trusted(w.project))
		},
	})
	hookSet, err := run.ResolveHookSet(w.project, run.Trusted(w.project))
	if err != nil {
		w.failTask(ctx, task, err.Error())
		return
	}
	// Chain the hook notifier onto whatever the extension installer already
	// published; replacing it would stop extension lifecycle events.
	priorObserve := runCfg.ObserveEvent
	_, onEvent := gates.InstallDriver(ctx, &runCfg, hookSet, run.HookDeps{SessionID: runCfg.SessionID, ProjectDir: w.project, WarnLog: os.Stderr}, "startup", priorObserve)
	runCfg.ObserveEvent = onEvent

	runID := fmt.Sprintf("run-%d", time.Now().UnixNano())
	stream := runtime.StartRun(ctx, agentCtx, runCfg)
	last, runErr := runtime.DrainStream(ctx, stream, runtime.StreamHandler{OnEvent: func(event agentcore.AgentEvent) {
		w.reportEvent(ctx, task, runID, event)
	}})
	w.mu.Lock()
	w.messages = agentCtx.Messages
	w.mu.Unlock()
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
	progress := manager.TaskProgress{}
	switch e := event.(type) {
	case agentcore.TurnStartEvent:
		progress.Step = "Thinking"
	case agentcore.ToolExecutionStartEvent:
		progress.Step = "Running " + e.ToolName
		progress.LastTool = e.ToolName
	case agentcore.ContextUsageEvent:
		progress.Tokens = e.Tokens
	default:
		return
	}
	payload, _ := json.Marshal(manager.ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, RunID: runID, Progress: progress})
	_ = w.notify(ctx, workerproto.ChannelEvents, "task.progress", payload)
}

func (w *worker) failTask(ctx context.Context, task manager.Task, reason string) {
	payload, _ := json.Marshal(struct {
		TaskID         string `json:"taskId"`
		Attempt        int    `json:"attempt"`
		WorkerInstance string `json:"workerInstance"`
		Reason         string `json:"reason"`
	}{task.ID, task.Attempt, task.WorkerInstance, reason})
	_ = w.notify(ctx, workerproto.ChannelEvents, "task.failed", payload)
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}
