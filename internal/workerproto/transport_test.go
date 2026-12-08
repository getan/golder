package workerproto

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// shortSocketDir returns a directory whose path leaves room for sockaddr_un on
// every platform. t.TempDir() includes the test name, which can exceed the
// 104-byte Unix socket limit on macOS.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gwp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestTransportRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(shortSocketDir(t), "s")
	listener, err := Listen(socket)
	if err != nil {
		// A sandbox that forbids AF_UNIX binds is an environment limitation,
		// not a protocol regression; the codec/peer tests still cover the wire.
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("socket bind not permitted in this sandbox: %v", err)
		}
		t.Fatal(err)
	}
	defer listener.Close()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		session, err := NewServerSessionWithToken(conn, "token")
		if err != nil {
			serverDone <- err
			return
		}
		var peer *Peer
		peer = NewPeer(session, HandlerFunc(func(_ context.Context, _ Channel, method string, _ json.RawMessage) (json.RawMessage, error) {
			if method == "task.assign" {
				if err := peer.Notify(context.Background(), ChannelEvents, "worker.status", json.RawMessage(`{"running":true}`)); err != nil {
					return nil, err
				}
				return json.RawMessage(`{"accepted":true}`), nil
			}
			return nil, nil
		}))
		go peer.Serve()
		serverDone <- nil
	}()

	conn, err := Dial(ctx, socket)
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewClientSessionWithToken(conn, "token")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	events := make(chan string, 1)
	peer := NewPeer(session, HandlerFunc(func(_ context.Context, _ Channel, method string, _ json.RawMessage) (json.RawMessage, error) {
		select {
		case events <- method:
		default:
		}
		return nil, nil
	}))
	go peer.Serve()
	defer peer.Close()
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	var result struct {
		Accepted bool `json:"accepted"`
	}
	if err := peer.Call(ctx, ChannelTask, "task.assign", json.RawMessage(`{"id":"task-1"}`), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Accepted {
		t.Fatal("assign was not accepted")
	}
	select {
	case method := <-events:
		if method != "worker.status" {
			t.Fatalf("notification = %q", method)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("notification not delivered")
	}
}
