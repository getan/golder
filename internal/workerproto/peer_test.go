package workerproto

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"
)

func TestPeerDuplexCallAndNotification(t *testing.T) {
	left, right := net.Pipe()
	clientSession, err := NewClientSession(left)
	if err != nil {
		t.Fatal(err)
	}
	serverSession, err := NewServerSession(right)
	if err != nil {
		t.Fatal(err)
	}
	notified := make(chan string, 1)
	server := NewPeer(serverSession, HandlerFunc(func(ctx context.Context, channel Channel, method string, params json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "worker.question":
			notified <- string(params)
			return json.RawMessage(`{"ok":true}`), nil
		case "worker.status":
			return json.RawMessage(`{"status":"running"}`), nil
		default:
			return nil, &RPCError{Code: -32601, Message: "unknown method"}
		}
	}))
	client := NewPeer(clientSession, HandlerFunc(func(context.Context, Channel, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}))
	go server.Serve()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var status struct {
		Status string `json:"status"`
	}
	if err := client.Call(ctx, ChannelTask, "worker.status", nil, &status); err != nil {
		t.Fatal(err)
	}
	if status.Status != "running" {
		t.Fatalf("status = %+v", status)
	}
	if err := client.Notify(ctx, ChannelQA, "worker.question", json.RawMessage(`{"body":"why?"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-notified:
		if got != `{"body":"why?"}` {
			t.Fatalf("notification = %s", got)
		}
	case <-ctx.Done():
		t.Fatal("notification not delivered")
	}
}

func TestSessionRejectsBadToken(t *testing.T) {
	left, right := net.Pipe()
	client, err := NewClientSessionWithToken(left, "right")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServerSessionWithToken(right, "wrong")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		_, err := client.OpenChannel(ChannelTask)
		done <- err
	}()
	if _, err := server.AcceptChannel(); err == nil {
		t.Fatal("expected authentication failure")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("client open did not finish")
	}
}

// TestNotificationDoesNotBlockResponse pins the concurrency contract: a
// notification handler that waits on an application lock must not stall the
// response to an in-flight call whose caller holds that lock. Without async
// dispatch this deadlocks, which is exactly the shape of manager.assign:
// manager holds its task lock while the worker's progress notification tries to
// take it.
func TestNotificationDoesNotBlockResponse(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	clientSession, err := NewClientSession(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	serverSession, err := NewServerSession(serverConn)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()
	defer serverSession.Close()

	var server *Peer
	server = NewPeer(serverSession, HandlerFunc(func(ctx context.Context, channel Channel, _ string, _ json.RawMessage) (json.RawMessage, error) {
		// Notify on the same channel before answering.
		if err := server.Notify(ctx, channel, "progress", nil); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"ok":true}`), nil
	}))
	go server.Serve()
	defer server.Close()

	var mu sync.Mutex
	mu.Lock() // held by the caller until the response arrives
	client := NewPeer(clientSession, HandlerFunc(func(context.Context, Channel, string, json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		mu.Unlock()
		return nil, nil
	}))
	go client.Serve()
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Call(ctx, ChannelTask, "assign", nil, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("call failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("response was blocked behind the notification handler")
	}
	mu.Unlock()
}
