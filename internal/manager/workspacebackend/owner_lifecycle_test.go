package workspacebackend

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/swarmlease"
)

func TestOwnedStoppedWorkerIsNotRestartedWithoutFreshWatch(t *testing.T) {
	owner, err := swarmlease.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	b := NewWorkspaceBackend("test")
	defer b.Close()
	b.SetSwarmOwner(owner, "conversation")
	_, err = b.StartWorker(context.Background(), manager.Worker{GWPSocket: "old-socket", PaneID: "old-pane", Status: manager.WorkerStopped})
	if err == nil || !strings.Contains(err.Error(), "create a new worker") {
		t.Fatalf("stopped worker was not safely rejected: %v", err)
	}
}
