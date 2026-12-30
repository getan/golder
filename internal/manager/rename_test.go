package manager

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

type renameCall struct {
	workerID string
	name     string
}

type recordingRenameBackend struct {
	*fakeBackend
	renameMu  sync.Mutex
	renamed   []renameCall
	renameErr error
}

func (b *recordingRenameBackend) RenameWorker(_ context.Context, worker Worker, name string) error {
	b.renameMu.Lock()
	defer b.renameMu.Unlock()
	if b.renameErr != nil {
		return b.renameErr
	}
	b.renamed = append(b.renamed, renameCall{workerID: worker.ID, name: name})
	return nil
}

func TestRenameWorkerChangesDisplayNameAndPreservesIdentity(t *testing.T) {
	ctx := t.Context()
	backend := &recordingRenameBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "first", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "second")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != worker.ID || renamed.WorkerInstance != worker.WorkerInstance || renamed.Name != "second" {
		t.Fatalf("renamed worker identity changed: before=%+v after=%+v", worker, renamed)
	}
	stored, ok := m.WorkersByID(worker.ID)
	if !ok || stored.Name != "second" {
		t.Fatalf("stored worker after rename = %+v ok=%v", stored, ok)
	}
	backend.renameMu.Lock()
	calls := append([]renameCall(nil), backend.renamed...)
	backend.renameMu.Unlock()
	if len(calls) != 1 || calls[0].workerID != worker.ID || calls[0].name != "second" {
		t.Fatalf("backend rename calls = %+v", calls)
	}

	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "other", Project: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "OTHER"); err == nil {
		t.Fatal("case-insensitive duplicate worker name was accepted")
	}
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, "wrong-instance", "third"); err == nil {
		t.Fatal("rename accepted a changed worker instance")
	}
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "bad/name"); err == nil {
		t.Fatal("invalid worker name was accepted")
	}

	backend.renameErr = errors.New("pane rename failed")
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "third"); err == nil {
		t.Fatal("rename succeeded despite backend failure")
	}
	if stored, _ := m.WorkersByID(worker.ID); stored.Name != "second" {
		t.Fatalf("failed rename changed registry name: %+v", stored)
	}
}

func TestRenameStoppedWorkerRejected(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "stopped", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.StopWorker(ctx, worker.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "renamed"); err == nil {
		t.Fatal("stopped worker rename was accepted")
	}
}
