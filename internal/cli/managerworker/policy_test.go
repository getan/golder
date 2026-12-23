package managerworker

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/workerproto"
)

func TestRunningWorkerChecksLiveOwnerPermissions(t *testing.T) {
	w := newTestWorker()
	w.project, w.token = t.TempDir(), "policy-test-token"
	mode := permissions.New(permissions.Auto)
	clientConn, serverConn := net.Pipe()
	serverDone := make(chan struct{})
	go func() { w.serveConn(serverConn); close(serverDone) }()
	session, err := workerproto.NewClientSessionWithToken(clientConn, w.token)
	if err != nil {
		t.Fatal(err)
	}
	parent := workerproto.NewPeer(session, workerproto.HandlerFunc(func(_ context.Context, channel workerproto.Channel, method string, _ json.RawMessage) (json.RawMessage, error) {
		if channel != workerproto.ChannelControl || method != "owner.permissions" {
			t.Errorf("unexpected owner control call: %s", method)
		}
		return json.Marshal(map[string]string{"mode": mode.Mode().String()})
	}))
	go parent.Serve()
	defer func() { _ = parent.Close(); <-serverDone }()
	steps := make(chan struct{}, 2)
	defer close(steps)
	results := make(chan error, 3)
	w.runTask = func(ctx context.Context, task manager.Task, _ bool) {
		results <- w.checkOwnerPermission(ctx, task, permissions.Auto)
		<-steps
		results <- w.checkOwnerPermission(ctx, task, permissions.Auto)
		<-steps
		results <- w.checkOwnerPermission(ctx, task, permissions.Auto)
	}
	task := manager.Task{ID: "task", Attempt: 1, WorkerInstance: "instance"}
	raw, _ := json.Marshal(task)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := parent.Call(ctx, workerproto.ChannelTask, "task.assign", raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-results; err != nil {
		t.Fatalf("unchanged owner policy was rejected: %v", err)
	}
	mode.Set(permissions.Ask)
	steps <- struct{}{}
	if err := <-results; err == nil {
		t.Fatal("worker continued after the owner tightened permissions")
	}
	mode.Set(permissions.Auto)
	_ = parent.Close()
	<-serverDone
	steps <- struct{}{}
	if err := <-results; err == nil {
		t.Fatal("worker continued without an owner policy connection")
	}
	w.mu.Lock()
	done := w.runDone
	w.mu.Unlock()
	<-done
}
