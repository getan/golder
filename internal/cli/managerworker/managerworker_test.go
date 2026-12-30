package managerworker

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/workerproto"
)

func newTestWorker() *worker {
	return &worker{
		project: "/repo", providerReady: true,
		steering: make(chan agentcore.AgentMessage, 8),
		pending:  make(map[string]chan manager.Question),
		peers:    make(map[*workerproto.Peer]struct{}),
		runTask:  func(context.Context, manager.Task, bool) {},
	}
}

func TestHandleStatusAndPing(t *testing.T) {
	w := newTestWorker()
	result, err := w.handle(context.Background(), 0, "ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(result) != `{"pong":true}` {
		t.Fatalf("ping = %s", result)
	}
	result, err = w.handle(context.Background(), 0, "worker.status", nil)
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Running bool   `json:"running"`
		TaskID  string `json:"taskId"`
	}
	if err := json.Unmarshal(result, &status); err != nil {
		t.Fatal(err)
	}
	if status.Running || status.TaskID != "" {
		t.Fatalf("idle status = %+v", status)
	}
	if _, err := w.handle(context.Background(), 0, "unknown", nil); err == nil {
		t.Fatal("unknown method was accepted")
	}
}

func TestAssignRunsTaskAndRejectsBusy(t *testing.T) {
	w := newTestWorker()
	started := make(chan manager.Task, 1)
	release := make(chan struct{})
	w.runTask = func(_ context.Context, task manager.Task, reopen bool) {
		started <- task
		<-release
	}
	assign, _ := json.Marshal(manager.Task{ID: "task-1", Attempt: 1, WorkerInstance: "inst"})
	if _, err := w.handle(context.Background(), 0, "task.assign", assign); err != nil {
		t.Fatal(err)
	}
	select {
	case task := <-started:
		if task.ID != "task-1" {
			t.Fatalf("task = %+v", task)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("task did not start")
	}
	if _, err := w.handle(context.Background(), 0, "task.assign", assign); err == nil {
		t.Fatal("a second concurrent assign was accepted")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		w.mu.Lock()
		running := w.running
		w.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker stayed busy after the task finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := w.handle(context.Background(), 0, "task.assign", json.RawMessage(`{}`)); err == nil {
		t.Fatal("assign without a task id was accepted")
	}
}

func TestAssignWritesTaskHeaderToWorkerPane(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	w := newTestWorker()
	var buf bytes.Buffer
	w.pane = &paneFeed{out: &buf}
	started := make(chan struct{})
	w.runTask = func(context.Context, manager.Task, bool) { close(started) }
	assign, _ := json.Marshal(manager.Task{ID: "task-1", Attempt: 1, WorkerInstance: "inst", WorkerName: "fresh-worker"})
	if _, err := w.handle(context.Background(), 0, "task.assign", assign); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not start")
	}
	if got := buf.String(); !strings.Contains(got, paneTaskHeaderColor) || !strings.Contains(got, "fresh-worker") {
		t.Fatalf("worker pane did not print highlighted task header: %q", got)
	}
}

func TestUnreadyProviderRejectsTaskBeforeRunning(t *testing.T) {
	w := newTestWorker()
	w.providerReady, w.providerIssue = false, "credential unavailable"
	started := false
	w.runTask = func(context.Context, manager.Task, bool) { started = true }
	args, _ := json.Marshal(manager.Task{ID: "task-1", Attempt: 1, WorkerInstance: "instance"})
	for _, method := range []string{"task.assign", "task.reopen"} {
		if _, err := w.handle(t.Context(), 0, method, args); err == nil {
			t.Errorf("%s accepted an unready provider", method)
		}
	}
	if started || w.running || w.current.ID != "" {
		t.Fatal("unready worker mutated task state")
	}
}

func TestProviderReadinessAllowsLocalOllamaWithoutKey(t *testing.T) {
	credential := launchcfg.ResolveCredential("ollama", "", "")
	if ready, issue := providerReadiness("llama3", "", "ollama", credential); !ready || issue != "" {
		t.Fatalf("local provider readiness = %v, %q", ready, issue)
	}
}

func TestManagerAnswerRoutesToWaiterOrSteering(t *testing.T) {
	w := newTestWorker()
	waiting := make(chan manager.Question, 1)
	w.pending["q-1"] = waiting
	w.running, w.current = true, manager.Task{ID: "task-1"}
	answer, _ := json.Marshal(manager.TaskQuestion{Subscription: manager.Subscription{TaskID: "task-1"}, Question: manager.Question{ID: "q-1", Answer: "reuse middleware", Status: "answered"}})
	if _, err := w.handle(context.Background(), 0, "manager.answer", answer); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-waiting:
		if got.Answer != "reuse middleware" {
			t.Fatalf("answer = %+v", got)
		}
	default:
		t.Fatal("answer did not reach the blocked tool")
	}
	w.mu.Lock()
	_, stillPending := w.pending["q-1"]
	w.mu.Unlock()
	if stillPending {
		t.Fatal("pending answer was not cleared")
	}

	// An answer with no blocked tool is steering for the running loop.
	if _, err := w.handle(context.Background(), 0, "manager.answer", answer); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-w.steering:
		user, ok := message.(agentcore.UserMessage)
		if !ok {
			t.Fatalf("steering message = %T, want UserMessage", message)
		}
		if got := agentcore.ContentToText(user.Content); got != "Manager answer: reuse middleware" {
			t.Fatalf("steering = %q", got)
		}
	default:
		t.Fatal("unmatched answer was not queued as steering")
	}
}

func TestQuestionRequiresRunningTask(t *testing.T) {
	w := newTestWorker()
	question, _ := json.Marshal(manager.TaskQuestion{Subscription: manager.Subscription{TaskID: "task-1"}, Question: manager.Question{ID: "q-1", Body: "which file?"}})
	if _, err := w.handle(context.Background(), 0, "worker.question", question); err == nil {
		t.Fatal("question was accepted while idle")
	}
	w.mu.Lock()
	w.running, w.current = true, manager.Task{ID: "task-1"}
	w.mu.Unlock()
	if _, err := w.handle(context.Background(), 0, "worker.question", question); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-w.steering:
		user, ok := message.(agentcore.UserMessage)
		if !ok {
			t.Fatalf("steering message = %T, want UserMessage", message)
		}
		if got := agentcore.ContentToText(user.Content); got != "Manager question q-1: which file?" {
			t.Fatalf("steering = %q", got)
		}
	default:
		t.Fatal("manager question was not queued")
	}
}

func TestNotifyBuffersWithoutPeer(t *testing.T) {
	w := newTestWorker()
	payload := json.RawMessage(`{"taskId":"task-1"}`)
	if err := w.notify(context.Background(), 0, "task.progress", payload); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.events) != 1 || w.events[0].Method != "task.progress" {
		t.Fatalf("buffered events = %+v", w.events)
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("hello", 10); got != "hello" {
		t.Fatalf("short text = %q", got)
	}
	if got := truncateRunes("hello", 3); got != "hel…" {
		t.Fatalf("long text = %q", got)
	}
	if got := truncateRunes("héllo", 2); got != "hé…" {
		t.Fatalf("unicode text = %q", got)
	}
}

// TestRunRejectsMissingFlags pins the argument contract before any provider or
// workspace work happens.
func TestRunRejectsMissingFlags(t *testing.T) {
	if code := Run(context.Background(), []string{"--socket", "s"}, nil); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// TestProviderReadinessAcceptsAmbientEnvironmentCredential pins the regression
// that made every worker report "no credential resolved for provider
// commandcode" while running fine: an inherited provider environment variable
// leaves ResolvedValue empty by design, so readiness must read Status.Available.
func TestProviderReadinessAcceptsAmbientEnvironmentCredential(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("COMMANDCODE_API_KEY", "env-secret-must-not-be-returned")

	credential := launchcfg.ResolveCredential("commandcode", "", "")
	if credential.ResolvedValue() != "" {
		t.Fatalf("environment credential unexpectedly resolved a value: %q", credential.ResolvedValue())
	}
	if !credential.Status.Available || credential.Status.Source != launchcfg.CredentialEnvironment {
		t.Fatalf("status = %+v", credential.Status)
	}

	ready, issue := providerReadiness("deepseek/deepseek-v4.1-flash", "", "commandcode", credential)
	if !ready || issue != "" {
		t.Fatalf("readiness = %v %q, want a ready worker", ready, issue)
	}
}

// TestProviderReadinessReportsMissingCredential keeps the check honest: a
// provider with neither a named nor an environment credential is not ready.
func TestProviderReadinessReportsMissingCredential(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	// A developer machine may well export the provider key this test needs to
	// be absent; an empty value is what EnvCredentialVar already rejects.
	t.Setenv("COMMANDCODE_API_KEY", "")

	credential := launchcfg.ResolveCredential("commandcode", "", "")
	if credential.Status.Available || credential.Status.Source != launchcfg.CredentialMissing {
		t.Fatalf("status = %+v", credential.Status)
	}

	ready, issue := providerReadiness("deepseek/deepseek-v4.1-flash", "", "commandcode", credential)
	if ready || issue != "no credential resolved for provider commandcode" {
		t.Fatalf("readiness = %v %q", ready, issue)
	}
}

// TestProviderReadinessRejectsUnconfiguredWorker covers the two local
// configuration misses that come before the credential check.
func TestProviderReadinessRejectsUnconfiguredWorker(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	credential := launchcfg.ResolveCredential("", "", "")

	if ready, issue := providerReadiness("", "", "", credential); ready || issue != "no model resolved for this worker" {
		t.Fatalf("missing model = %v %q", ready, issue)
	}
	if ready, issue := providerReadiness("m", "", "", credential); ready || issue != "no provider or base URL configured" {
		t.Fatalf("missing provider = %v %q", ready, issue)
	}
}
