package manager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLeaseSurvivesManagerRestart(t *testing.T) {
	ctx := t.Context()
	root, repo := t.TempDir(), t.TempDir()
	backend := newFakeBackend()
	m, err := NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: name, Project: repo}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "first writer", Mode: "write", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	first, err = m.AssignTask(ctx, first.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	leases := m.Leases()
	if len(leases) != 1 || leases[0].ID != first.WriteScope.LeaseID || !leases[0].ExpiresAt.Equal(first.WriteScope.LeaseExpiresAt) {
		t.Fatalf("restored leases: %+v", leases)
	}
	nested := filepath.Join(repo, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	second, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "second writer", Mode: "write", Repo: nested})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := m.registry.Get("second")
	other.Project = nested
	if err := m.registry.Upsert(ctx, other); err != nil {
		t.Fatal(err)
	}
	second, err = m.AssignTask(ctx, second.ID, "second")
	if err != nil || second.WriteScope.LeaseID == "" || second.WriteScope.LeaseID == first.WriteScope.LeaseID {
		t.Fatalf("parallel authorization: %+v, %v", second, err)
	}
	m.mu.Lock()
	err = m.sweepLeasesLocked(leases[0].ExpiresAt.Add(time.Second))
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Task(first.ID); got.BlockedReason != "lease_expired" || got.WriteScope.LeaseID != "" {
		t.Fatalf("expired task: %+v", got)
	}
	if _, err := m.SubmitReview(ctx, first.ID, first.Attempt, first.WorkerInstance); err == nil {
		t.Fatal("expired attempt entered review")
	}
}

type replayBackend struct {
	*fakeBackend
	result WorkerReplay
	last   Subscription
}

func (b *replayBackend) Replay(_ context.Context, _ Worker, sub Subscription) (WorkerReplay, error) {
	b.last = sub
	return b.result, nil
}

func TestReplayPersistsCursorAndRecoversGap(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	b := &replayBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(root, b)
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	w.GWPSocket = "fixture"
	if err := m.registry.Upsert(ctx, w); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "report"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	identity := Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: w.WorkerInstance}
	payload, _ := json.Marshal(EvidenceRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: w.WorkerInstance, Evidence: Evidence{Kind: "summary", Summary: "fixture", Redacted: true}})
	b.result = WorkerReplay{Subscription: identity, LastSeq: 13, Gap: true, Running: true, Progress: TaskProgress{Step: "restored", Tokens: 200}, Events: []WorkerEvent{{Seq: 10, Method: "task.evidence", Params: payload}}}
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tasks.snapshot.json"), []byte("incomplete snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(root, b)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Task(task.ID)
	if b.last.FromSeq != 13 || len(got.Evidence) != 1 || !got.ReplayGap || got.Progress.Step != "restored" {
		t.Fatalf("sync request=%+v; task=%+v", b.last, got)
	}
	got.Evidence[0].Summary = "changed by caller"
	if current, _ := m.Task(task.ID); current.Evidence[0].Summary != "fixture" {
		t.Fatal("snapshot exposed mutable store state")
	}
}

func TestUncertainDispatchReconcilesBeforeRetry(t *testing.T) {
	ctx := t.Context()
	b := &replayBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(t.TempDir(), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	w.GWPSocket = "fixture"
	if err := m.registry.Upsert(ctx, w); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "report"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	identity := Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: w.WorkerInstance}
	if _, err := m.BlockTask(ctx, task.ID, task.Attempt, task.WorkerInstance, "dispatch_unknown"); err != nil {
		t.Fatal(err)
	}
	b.result = WorkerReplay{Subscription: identity, Running: true}
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Task(task.ID); got.Status != TaskRunning || got.BlockedReason != "" {
		t.Fatalf("accepted dispatch was not reconciled: %+v", got)
	}
	if _, err := m.BlockTask(ctx, task.ID, task.Attempt, task.WorkerInstance, "dispatch_unknown"); err != nil {
		t.Fatal(err)
	}
	b.result = WorkerReplay{}
	if _, err = m.AssignTask(ctx, task.ID, w.ID); err == nil {
		t.Fatal("an unknown worker state must not permit another attempt")
	}
	if task, _ = m.Task(task.ID); task.Attempt != 1 || task.Status != TaskBlocked {
		t.Fatalf("unknown attempt was not fenced: %+v", task)
	}
}

func TestManagerRepairsLegacyReadOnlyDispatchFailure(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	backend := newFakeBackend()
	m, err := NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "observed", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	m.registry.mu.Lock()
	stored := m.registry.workers[w.ID]
	stored.GWPSocket, stored.GWPTokenFile = "", ""
	m.registry.workers[w.ID] = stored
	m.registry.mu.Unlock()
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "legacy residue"})
	if err != nil {
		t.Fatal(err)
	}
	task.Assignee, task.WorkerInstance, task.SessionID = w.ID, w.WorkerInstance, w.SessionID
	task.Attempt = 1
	task.Status, task.BlockedReason = TaskBlocked, "dispatch_unknown"
	if _, err := m.tasks.Append(EventTaskBlocked, task); err != nil {
		t.Fatal(err)
	}
	if err := m.registry.setStatus(ctx, w.ID, WorkerBusy); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got, _ := m.Task(task.ID); got.Status != TaskQueued || got.Attempt != 0 || got.Assignee != "" || got.BlockedReason != "" {
		t.Fatalf("legacy task was not repaired: %+v", got)
	}
	if _, ok := m.registry.Get(w.ID); ok {
		t.Fatal("legacy discovered worker was not removed")
	}
}

func TestManagerRepairsOnlyIncompleteLogTail(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "tasks.jsonl")
	snapshot := filepath.Join(root, "tasks.snapshot.json")
	store, err := OpenTaskStore(path, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(EventTaskCreated, Task{ID: "committed", Status: TaskQueued}); err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := append(append([]byte(nil), committed...), []byte(`{"seq":2,"task":`)...)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenTaskStore(path, snapshot)
	if err != nil || len(reader.List()) != 1 {
		t.Fatalf("read-only projection could not read the committed prefix: %v", err)
	}
	if bytes, err := os.ReadFile(path); err != nil || string(bytes) != string(torn) {
		t.Fatalf("read-only projection modified the log: %v", err)
	}
	m, err := NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if bytes, err := os.ReadFile(path); err != nil || string(bytes) != string(committed) {
		t.Fatalf("manager did not repair just the incomplete append: %v", err)
	}
	if _, err := m.CreateTask(t.Context(), CreateTaskRequest{Goal: "after recovery"}); err != nil {
		t.Fatal(err)
	}
	reader, err = OpenTaskStore(path, snapshot)
	if err != nil || len(reader.List()) != 2 {
		t.Fatalf("could not read the next append: %v", err)
	}
}
