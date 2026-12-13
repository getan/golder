package managercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/filelock"
	"github.com/getan/golder/internal/manager"
)

// tasksTestBackend satisfies manager.Backend without doing anything. These tests
// only exercise task storage, so every worker operation is an inert stub rather
// than an embedded nil interface that would panic if a path ever reached it.
type tasksTestBackend struct{}

func (tasksTestBackend) ListWorkers(context.Context) ([]manager.Worker, error) { return nil, nil }
func (tasksTestBackend) CreateWorker(context.Context, manager.CreateWorkerRequest) (manager.Worker, error) {
	return manager.Worker{}, nil
}
func (tasksTestBackend) StartWorker(_ context.Context, worker manager.Worker) (manager.Worker, error) {
	return worker, nil
}
func (tasksTestBackend) StopWorker(context.Context, manager.Worker) error          { return nil }
func (tasksTestBackend) DestroyWorker(context.Context, manager.Worker, bool) error { return nil }
func (tasksTestBackend) Send(context.Context, manager.Worker, string, json.RawMessage) error {
	return nil
}

// TestTasksReadsWithoutTheWriterLease is the whole point of the lock-free path:
// an operator must be able to inspect tasks while a manager owns the session.
// The lease is taken here explicitly, so the test fails if Run ever goes back to
// NewManager for this command.
func TestTasksReadsWithoutTheWriterLease(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	root := filepath.Join(home, "manager")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	// Seed one task through a real manager, then close it so the lease is free.
	m, err := manager.NewManager(root, tasksTestBackend{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := m.CreateTask(context.Background(), manager.CreateTaskRequest{Goal: "inspect me"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// Another process owns the session now.
	unlock, err := filelock.Acquire(filepath.Join(root, "manager"))
	if err != nil {
		t.Fatalf("could not take the writer lease: %v", err)
	}
	defer unlock()

	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"tasks", "--json"}, &stdout, &stderr, "test")
	if code != 0 {
		t.Fatalf("tasks exited %d: %s", code, stderr.String())
	}
	var tasks []manager.Task
	if err := json.Unmarshal(stdout.Bytes(), &tasks); err != nil {
		t.Fatalf("output is not a task list: %v (%q)", err, stdout.String())
	}
	if len(tasks) != 1 || tasks[0].ID != created.ID {
		t.Fatalf("tasks = %+v, want the seeded task %s", tasks, created.ID)
	}
}

// TestTasksReadOnlyMatchesLiveTable keeps the two paths telling the same story:
// the lock-free read is a different door to the same projection, not a different
// output format.
func TestTasksReadOnlyMatchesLiveTable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	root := filepath.Join(home, "manager")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := manager.NewManager(root, tasksTestBackend{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := m.CreateTask(context.Background(), manager.CreateTaskRequest{Goal: "same everywhere"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"tasks"}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("tasks exited %d: %s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "TASK") || !strings.Contains(got, created.ID) || !strings.Contains(got, "same everywhere") {
		t.Fatalf("table = %q, want the header and the seeded task", got)
	}
}

// TestTasksReadOnlyEmptyState stays quiet rather than failing when nothing has
// been recorded yet.
func TestTasksReadOnlyEmptyState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "manager"), 0o700); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"tasks", "--json"}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("tasks exited %d: %s", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "null" && got != "[]" {
		t.Fatalf("empty state output = %q", got)
	}
}
