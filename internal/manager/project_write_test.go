package manager

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDirectProjectWriteCanRunAlongsideWorker(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	repo := t.TempDir()
	nested := filepath.Join(repo, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: nested})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "worker edit", Mode: "write", Repo: nested})
	if err != nil {
		t.Fatal(err)
	}
	failedEdit := errors.New("edit failed")
	err = m.WithProjectWrite(ctx, repo, func() error {
		if _, err := m.AssignTask(ctx, task.ID, w.ID); err != nil {
			t.Fatalf("worker assignment during direct edit: %v", err)
		}
		return failedEdit
	})
	if !errors.Is(err, failedEdit) || len(m.Leases()) != 1 {
		t.Fatalf("worker authorization after failed direct edit: %+v, %v", m.Leases(), err)
	}
	if err := m.WithProjectWrite(ctx, repo, func() error {
		return nil
	}); err != nil {
		t.Fatalf("direct write with active worker: %v", err)
	}
}
