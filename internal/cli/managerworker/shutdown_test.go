package managerworker

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/getan/golder/internal/workerproto"
)

func TestWorkerExitRequiresConfirmedCancellationAndCleanup(t *testing.T) {
	w := newTestWorker()
	exited := 0
	w.exit = func() { exited++ }
	if _, err := w.handle(context.Background(), workerproto.ChannelControl, "worker.exit", nil); err == nil {
		t.Fatal("worker exited without a preceding cancellation")
	}
	w.cleanupErr = errors.New("operator controls a task pane")
	if _, err := w.handle(context.Background(), workerproto.ChannelControl, "worker.cancel", nil); err == nil {
		t.Fatal("cancellation claimed success despite incomplete cleanup")
	}
	if _, err := w.handle(context.Background(), workerproto.ChannelControl, "worker.exit", nil); err == nil || exited != 0 {
		t.Fatalf("worker exited with incomplete cleanup: exited=%d err=%v", exited, err)
	}
	w.cleanupErr = nil
	if _, err := w.handle(context.Background(), workerproto.ChannelControl, "worker.cancel", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.handle(context.Background(), workerproto.ChannelTask, "worker.exit", nil); err == nil {
		t.Fatal("exit was accepted on a task channel")
	}
	if _, err := w.handle(context.Background(), workerproto.ChannelControl, "worker.exit", nil); err == nil || exited != 0 {
		t.Fatalf("exit accepted without an authenticated peer: exited=%d err=%v", exited, err)
	}
}

func TestWorkerExitAcknowledgesBeforeClosingItsControlPeer(t *testing.T) {
	w := newTestWorker()
	w.token = "test-token"
	exited := make(chan struct{})
	w.exit = func() { close(exited) }
	clientConn, serverConn := net.Pipe()
	served := make(chan struct{})
	go func() { w.serveConn(serverConn); close(served) }()
	session, err := workerproto.NewClientSessionWithToken(clientConn, w.token)
	if err != nil {
		t.Fatal(err)
	}
	peer := workerproto.NewPeer(session, nil)
	go peer.Serve()
	defer peer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.cancel", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := peer.Call(ctx, workerproto.ChannelControl, "worker.exit", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Fatal("worker exited before the caller closed its acknowledged peer")
	default:
	}
	_ = peer.Close()
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("worker did not exit after its acknowledged peer closed")
	}
	<-served
}
