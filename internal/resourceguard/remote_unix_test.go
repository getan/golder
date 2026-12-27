//go:build darwin || linux

package resourceguard

import (
	"crypto/sha256"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRemoteSupervisorUsesKernelPeerIdentity(t *testing.T) {
	owner := Process{Identity: Identity{PID: os.Getpid(), Start: 42}, Group: os.Getpid()}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}, processes: []Process{owner}}
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := os.NewFile(uintptr(fds[0]), "guardian-server")
	b := os.NewFile(uintptr(fds[1]), "guardian-client")
	defer a.Close()
	defer b.Close()
	server, err := net.FileConn(a)
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.FileConn(b)
	if err != nil {
		_ = server.Close()
		t.Fatal(err)
	}
	// FileConn duplicates descriptors; keeping the originals open would prevent
	// the peer from observing connection closure.
	_ = a.Close()
	_ = b.Close()
	done := make(chan error, 1)
	go func() { done <- ServeRemote(t.Context(), server, supervisor, "test-token") }()
	work, err := newAuthenticatedRemoteWork(t.Context(), client, "test-token", Scope{ID: "scope", Kind: ScopeMain}, sampler)
	if err != nil {
		t.Fatal(err)
	}
	outcome := work.Stop(t.Context(), Event{})
	if !outcome.Cleanup.KnownGone || outcome.Cleanup.Unknown {
		t.Fatalf("unused reservation cleanup=%+v", outcome)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("guardian connection did not close")
	}
	if active, waiting := supervisor.monitor.admission.Counts(); active != 0 || waiting != 0 {
		t.Fatalf("reservation leaked: active=%d waiting=%d", active, waiting)
	}
}

func TestRemoteClientDoesNotSendTokenToUnauthenticatedPeer(t *testing.T) {
	owner := Process{Identity: Identity{PID: os.Getpid(), Start: 42}, Group: os.Getpid()}
	sampler := &fakeSampler{processes: []Process{owner}}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, b := os.NewFile(uintptr(fds[0]), "impostor"), os.NewFile(uintptr(fds[1]), "client")
	server, err := net.FileConn(a)
	_ = a.Close()
	if err != nil {
		_ = b.Close()
		t.Fatal(err)
	}
	client, err := net.FileConn(b)
	_ = b.Close()
	if err != nil {
		_ = server.Close()
		t.Fatal(err)
	}
	defer server.Close()
	observed := make(chan int, 1)
	go func() {
		var request [4 + 32]byte
		if _, err := io.ReadFull(server, request[:]); err != nil {
			observed <- -1
			return
		}
		_, _ = server.Write(make([]byte, sha256.Size))
		_ = server.SetReadDeadline(time.Now().Add(time.Second))
		var after [256]byte
		n, _ := server.Read(after[:])
		observed <- n
	}()
	if _, err := newAuthenticatedRemoteWork(t.Context(), client, "test-private-token", Scope{}, sampler); err == nil {
		t.Fatal("unauthenticated guardian was accepted")
	}
	select {
	case n := <-observed:
		if n != 0 {
			t.Fatalf("client sent %d bytes after invalid proof", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("impostor connection did not close")
	}
}
