package manager

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/getan/golder/internal/permissions"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type sendRecord struct {
	WorkerID string
	Method   string
	Params   json.RawMessage
}

type fakeBackend struct {
	mu      sync.Mutex
	workers map[string]Worker
	sends   []sendRecord
	sendErr error
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{workers: make(map[string]Worker)}
}

func (b *fakeBackend) ListWorkers(context.Context) ([]Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Worker, 0, len(b.workers))
	for _, worker := range b.workers {
		out = append(out, worker)
	}
	return out, nil
}

func (b *fakeBackend) CreateWorker(_ context.Context, req CreateWorkerRequest) (Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.workers[req.Name]; ok {
		return Worker{}, errors.New("already exists")
	}
	workspace := req.Workspace
	if workspace == "" {
		workspace = req.Name
	}
	worker := Worker{
		ID: req.Name, Workspace: workspace, PaneID: "pane-" + req.Name,
		ConversationID: "conv-" + req.Name, WorkerInstance: "inst-" + req.Name,
		SessionID: "sess-" + req.Name, Project: req.Project, Provider: req.Provider,
		Model: req.Model, Thinking: req.Thinking, Role: req.Role,
		Capabilities: req.Capabilities, Status: WorkerReady, ProviderState: ProviderReady, StartedAt: time.Now().UTC(),
		GWPSocket: "socket-" + req.Name, GWPTokenFile: "token-" + req.Name,
	}
	b.workers[worker.ID] = worker
	return worker, nil
}

func (b *fakeBackend) StartWorker(_ context.Context, worker Worker) (Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	current, ok := b.workers[worker.ID]
	if !ok {
		return Worker{}, ErrWorkerNotFound
	}
	current.Status = WorkerReady
	b.workers[worker.ID] = current
	return current, nil
}

func (b *fakeBackend) StopWorker(_ context.Context, worker Worker) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	current, ok := b.workers[worker.ID]
	if !ok {
		return ErrWorkerNotFound
	}
	current.Status = WorkerStopped
	b.workers[worker.ID] = current
	return nil
}

func (b *fakeBackend) StopOwnedWorker(ctx context.Context, worker Worker) error {
	return b.StopWorker(ctx, worker)
}

func (b *fakeBackend) DestroyWorker(_ context.Context, worker Worker, force bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.workers[worker.ID]; !ok {
		return ErrWorkerNotFound
	}
	delete(b.workers, worker.ID)
	return nil
}

func (b *fakeBackend) Send(_ context.Context, worker Worker, method string, params json.RawMessage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sends = append(b.sends, sendRecord{WorkerID: worker.ID, Method: method, Params: params})
	return b.sendErr
}

func TestManagerWorkerLifecycleAndLease(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: "/repo", Provider: "opencode-go", Model: "deepseek"})
	if err != nil {
		t.Fatal(err)
	}
	if worker.PaneID == "" || worker.ConversationID == "" || worker.WorkerInstance == "" {
		t.Fatalf("worker identity incomplete: %+v", worker)
	}
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "ui", Project: "/repo", Provider: "opencode-go", Model: "deepseek"}); err != nil {
		t.Fatal(err)
	}
	first, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth", Repo: "/repo", Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, first.ID, "auth"); err != nil {
		t.Fatal(err)
	}
	second, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix ui", Repo: "/repo", Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, second.ID, "ui"); err != nil {
		t.Fatalf("parallel write assignment: %v", err)
	}
	if got, _ := m.tasks.Get(second.ID); got.Status != TaskRunning || got.WriteScope.LeaseID == "" {
		t.Fatalf("second task = %+v", got)
	}
	if err := m.DestroyWorker(ctx, "auth", false); err == nil {
		t.Fatal("destroy with active task should fail")
	}
	if err := m.DestroyWorker(ctx, "auth", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.tasks.Get(first.ID); got.Status != TaskFailed || got.BlockedReason != "worker_destroyed" {
		t.Fatalf("destroyed worker task = %+v", got)
	}
	if _, ok := m.registry.Get("auth"); ok {
		t.Fatal("destroyed worker still registered")
	}
	if len(m.Leases()) != 1 {
		t.Fatalf("other worker's authorization was lost: %+v", m.Leases())
	}
	if err := m.DestroyWorker(ctx, "ui", true); err != nil {
		t.Fatal(err)
	}
	if len(m.Leases()) != 0 {
		t.Fatalf("leases not released: %+v", m.Leases())
	}
}

func TestAssignRejectsReadOnlyWorkerWithoutMutation(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "observed", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	w.GWPSocket, w.GWPTokenFile = "", ""
	m.registry.mu.Lock()
	stored := m.registry.workers[w.ID]
	stored.GWPSocket, stored.GWPTokenFile = "", ""
	m.registry.workers[w.ID] = stored
	m.registry.mu.Unlock()
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "do not dispatch"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, w.ID); !errors.Is(err, ErrWorkerReadOnly) {
		t.Fatalf("assign error = %v, want ErrWorkerReadOnly", err)
	}
	if got, _ := m.Task(task.ID); got.Status != TaskQueued || got.Attempt != 0 || got.Assignee != "" {
		t.Fatalf("read-only assign mutated task: %+v", got)
	}
	if got, _ := m.registry.Get(w.ID); got.Status != WorkerReady {
		t.Fatalf("read-only assign mutated worker: %+v", got)
	}
	if row := m.View(time.Now()).Workers[0]; !row.ReadOnly || row.Dispatchable {
		t.Fatalf("read-only projection = %+v", row)
	}
}

func TestAssignmentSnapshotsManagerPathGrants(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	project := t.TempDir()
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	granted := filepath.Join(project, "docs")
	if _, err := m.GrantPath(w.ID, granted, "r", "dir"); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "read granted path"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(task.PathGrants) != 1 || task.PathGrants[0].Path != permissions.Canonical(granted) || task.PathGrants[0].WorkerID != w.ID {
		t.Fatalf("assignment path grants = %+v", task.PathGrants)
	}
	if _, err := m.GrantPath("", project, "r", "dir"); err == nil {
		t.Fatal("global path grant was accepted")
	}
	if _, err := m.GrantPath(w.ID, t.TempDir(), "r", "dir"); err == nil {
		t.Fatal("out-of-project path grant was accepted")
	}
}

func TestDispatchRejectionRollsBackTaskWorkerAndLease(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	repo := t.TempDir()
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "writer", Project: repo})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "write", Repo: repo, Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.sendErr = &WorkerRejectedError{Err: errors.New("busy")}
	backend.mu.Unlock()
	if _, err := m.AssignTask(ctx, task.ID, w.ID); err == nil {
		t.Fatal("rejected dispatch succeeded")
	}
	if got, _ := m.Task(task.ID); got.Status != TaskQueued || got.Attempt != 0 || got.WriteScope.LeaseID != "" {
		t.Fatalf("rejected dispatch did not roll back task: %+v", got)
	}
	if got, _ := m.registry.Get(w.ID); got.Status != WorkerReady {
		t.Fatalf("rejected dispatch did not roll back worker: %+v", got)
	}
	if len(m.Leases()) != 0 {
		t.Fatalf("rejected dispatch retained lease: %+v", m.Leases())
	}
}

func TestUnknownDispatchFailureRemainsFenced(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "unknown outcome"})
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.sendErr = errors.New("connection lost")
	backend.mu.Unlock()
	if _, err := m.AssignTask(ctx, task.ID, w.ID); err == nil {
		t.Fatal("unknown dispatch failure succeeded")
	}
	if got, _ := m.Task(task.ID); got.Status != TaskBlocked || got.BlockedReason != "dispatch_unknown" || got.Attempt != 1 {
		t.Fatalf("unknown dispatch was not fenced: %+v", got)
	}
	if got, _ := m.registry.Get(w.ID); got.Status != WorkerBusy {
		t.Fatalf("unknown dispatch worker = %+v", got)
	}
}

func TestReopenRejectionRollsBack(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "revise"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "needs_changes", Comments: []string{"fix"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.registry.setStatus(ctx, w.ID, WorkerReady); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.sendErr = &WorkerRejectedError{Err: errors.New("busy")}
	backend.mu.Unlock()
	if _, err := m.ReopenTask(ctx, task.ID); err == nil {
		t.Fatal("rejected reopen succeeded")
	}
	if got, _ := m.Task(task.ID); got.Status != TaskChangesRequested || got.Attempt != task.Attempt {
		t.Fatalf("rejected reopen did not roll back task: %+v", got)
	}
	if got, _ := m.registry.Get(w.ID); got.Status != WorkerReady {
		t.Fatalf("rejected reopen did not roll back worker: %+v", got)
	}
}

func TestManagerReviewQuestionLoop(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: "/repo", Provider: "opencode-go", Model: "deepseek"}); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth", Repo: "/repo", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, "auth")
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.WorkerQuestion(ctx, QuestionRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Body: "middleware or handler?", Blocking: true})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskBlocked || task.BlockedReason != "question" {
		t.Fatalf("question task = %+v", task)
	}
	select {
	case event := <-m.WakeEvents():
		if event.Kind != EventWorkerQuestion {
			t.Fatalf("wake event = %s", event.Kind)
		}
	default:
		t.Fatal("blocking question did not wake manager")
	}
	questionID := task.Questions[0].ID
	task, err = m.AnswerQuestion(ctx, AnswerRequest{TaskID: task.ID, QuestionID: questionID, Answer: "reuse middleware"})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskRunning {
		t.Fatalf("answered question task = %+v", task)
	}
	if _, err := m.AddEvidence(ctx, EvidenceRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Evidence: Evidence{Kind: "test", Summary: "go test ./...", Source: "bash", Redacted: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	task, err = m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "needs_changes", Comments: []string{"add negative test"}})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskChangesRequested || task.Review.Round != 1 {
		t.Fatalf("review task = %+v", task)
	}
	if _, err := m.ReopenTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, _ = m.tasks.Get(task.ID)
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	task, err = m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskDone {
		t.Fatalf("approved task = %+v", task)
	}
	if _, err := m.Progress(ctx, ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}); err == nil {
		t.Fatal("progress after done should fail")
	}
}

func TestManagerPersistenceAndWakeFiltering(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "manager")
	backend := newFakeBackend()
	m, err := NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: "/repo", Provider: "opencode-go", Model: "deepseek"}); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth", Repo: "/repo", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, "auth")
	if err != nil {
		t.Fatal(err)
	}
	for len(m.WakeEvents()) > 0 {
		<-m.WakeEvents()
	}
	if _, err := m.Progress(ctx, ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Progress: TaskProgress{Step: "testing", LastTool: "bash"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Progress(ctx, ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Progress: TaskProgress{Tokens: 1200}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.tasks.Get(task.ID); got.Progress.Step != "testing" || got.Progress.LastTool != "bash" || got.Progress.Tokens != 1200 {
		t.Fatalf("progress fields were not merged: %+v", got.Progress)
	}
	select {
	case event := <-m.WakeEvents():
		t.Fatalf("progress woke manager: %+v", event)
	default:
	}
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-m.WakeEvents():
		if event.Kind != EventTaskReview {
			t.Fatalf("wake event = %+v", event)
		}
	default:
		t.Fatal("review did not wake manager")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.Workers()) != 1 || len(reopened.Tasks()) != 1 {
		t.Fatalf("reopened workers=%d tasks=%d", len(reopened.Workers()), len(reopened.Tasks()))
	}
	got, _ := reopened.tasks.Get(task.ID)
	if got.Status != TaskReview {
		t.Fatalf("reopened task = %+v", got)
	}
}

func TestHandleWorkerEventFencesOtherWorkersAndAttempts(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, name := range []string{"auth", "ui"} {
		if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: name, Project: "/repo"}); err != nil {
			t.Fatal(err)
		}
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, "auth")
	if err != nil {
		t.Fatal(err)
	}
	progress := func() []byte {
		data, _ := json.Marshal(ProgressRequest{
			TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
			Progress: TaskProgress{Step: "testing"},
		})
		return data
	}
	if err := m.HandleWorkerEvent(ctx, "auth", "task.progress", progress()); err != nil {
		t.Fatal(err)
	}
	if err := m.HandleWorkerEvent(ctx, "ui", "task.progress", progress()); err == nil {
		t.Fatal("another worker's task event was accepted")
	}
	if _, err := m.Progress(ctx, ProgressRequest{TaskID: task.ID, Attempt: task.Attempt + 1, WorkerInstance: task.WorkerInstance}); err == nil {
		t.Fatal("a stale attempt was accepted")
	}
	review, _ := json.Marshal(struct {
		TaskID         string `json:"taskId"`
		Attempt        int    `json:"attempt"`
		WorkerInstance string `json:"workerInstance"`
	}{task.ID, task.Attempt, task.WorkerInstance})
	if err := m.HandleWorkerEvent(ctx, "auth", "task.review", review); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.tasks.Get(task.ID); got.Status != TaskReview {
		t.Fatalf("review task = %+v", got)
	}
}

func TestReopenBumpsAttemptAndRejectsOldEvents(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: "/repo"}); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, "auth")
	if err != nil {
		t.Fatal(err)
	}
	firstAttempt := task.Attempt
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "needs_changes", Comments: []string{"add a test"}}); err != nil {
		t.Fatal(err)
	}
	task, err = m.ReopenTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Attempt != firstAttempt+1 || task.Status != TaskRunning {
		t.Fatalf("reopened task = %+v", task)
	}
	if _, err := m.Progress(ctx, ProgressRequest{TaskID: task.ID, Attempt: firstAttempt, WorkerInstance: task.WorkerInstance}); err == nil {
		t.Fatal("an event from the old attempt was accepted")
	}
	if worker, _ := m.registry.Get("auth"); worker.Status != WorkerBusy {
		t.Fatalf("worker status = %s, want busy", worker.Status)
	}
}

func TestWorkerAnswerRequiresAttemptFence(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AskWorker(ctx, QuestionRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Body: "Which case?", Blocking: true})
	if err != nil {
		t.Fatal(err)
	}
	questionID := task.Questions[len(task.Questions)-1].ID
	if _, err := m.WorkerAnswer(ctx, AnswerRequest{TaskID: task.ID, QuestionID: questionID, Answer: "failure cases"}); err == nil {
		t.Fatal("worker answer without attempt fencing was accepted")
	}
	if _, err := m.WorkerAnswer(ctx, AnswerRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, QuestionID: questionID, Answer: "failure cases"}); err != nil {
		t.Fatal(err)
	}
}

func TestReopenStartsStoppedWorker(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "fix auth"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "needs_changes", Comments: []string{"add a test"}}); err != nil {
		t.Fatal(err)
	}
	w.Status = WorkerStopped
	if err := m.registry.Upsert(ctx, w); err != nil {
		t.Fatal(err)
	}
	task, err = m.ReopenTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskRunning || task.Attempt != 2 {
		t.Fatalf("reopened task = %+v", task)
	}
	if worker, _ := m.registry.Get(w.ID); worker.Status != WorkerBusy {
		t.Fatalf("worker status = %s, want busy", worker.Status)
	}
}

func TestSyncRegistryKeepsBusyAndMetadata(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "auth", Project: "/repo", Provider: "p", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "x", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.workers[worker.ID] = Worker{ID: worker.ID, Workspace: worker.Workspace, PaneID: worker.PaneID, WorkerInstance: worker.WorkerInstance, Status: WorkerReady}
	backend.mu.Unlock()
	if err := m.SyncRegistry(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := m.registry.Get(worker.ID)
	if got.Status != WorkerBusy {
		t.Fatalf("discovery downgraded a busy worker to %s", got.Status)
	}
	if got.Project != "/repo" || got.Provider != "p" || got.Model != "m" {
		t.Fatalf("discovery erased worker metadata: %+v", got)
	}
}

func TestSyncRegistryDoesNotAdoptOrdinaryPanes(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	managed, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "managed", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.workers["ordinary/pane"] = Worker{ID: "ordinary/pane", Workspace: "ordinary", PaneID: "pane", WorkerInstance: "ordinary-instance", Status: WorkerReady}
	backend.mu.Unlock()
	if err := m.SyncRegistry(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.registry.Get("ordinary/pane"); ok {
		t.Fatal("ordinary pane was adopted by the manager")
	}
	if got := m.Workers(); len(got) != 1 || got[0].ID != managed.ID {
		t.Fatalf("manager workers = %+v", got)
	}
}
