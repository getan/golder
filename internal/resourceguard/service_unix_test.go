//go:build darwin || linux

package resourceguard

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type queuedGuardianListener struct {
	connections chan net.Conn
	done        chan struct{}
	once        sync.Once
}

func (l *queuedGuardianListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *queuedGuardianListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (*queuedGuardianListener) Addr() net.Addr { return &net.UnixAddr{Name: "test", Net: "unix"} }

func guardianTestPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, b := os.NewFile(uintptr(fds[0]), "server"), os.NewFile(uintptr(fds[1]), "client")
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
	return server, client
}

func TestRemoteServiceRunsJournaledAuthenticatedReservation(t *testing.T) {
	owner := Process{Identity: Identity{PID: os.Getpid(), Start: 42}, Group: os.Getpid()}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}, processes: []Process{owner}}
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "guardian")
	journal, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	token := strings.Repeat("x", 32)
	service, err := NewRemoteService(supervisor, journal, token)
	if err != nil {
		t.Fatal(err)
	}
	listener := &queuedGuardianListener{connections: make(chan net.Conn, 1), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.serveListener(ctx, listener, time.Hour) }()
	server, client := guardianTestPair(t)
	listener.connections <- server
	work, err := newAuthenticatedRemoteWork(t.Context(), client, token, Scope{ID: "scope", Kind: ScopeMain}, sampler)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "active")); err != nil {
		t.Fatalf("active reservation was not journaled: %v", err)
	}
	if out := work.Stop(t.Context(), Event{}); !out.Cleanup.KnownGone || out.Cleanup.Unknown {
		t.Fatalf("unused reservation cleanup=%+v", out)
	}
	server, client = guardianTestPair(t)
	listener.connections <- server
	status, err := probeRemote(t.Context(), client, token, sampler)
	if err != nil || !status.Monitoring || !status.Healthy || !status.Ready || len(status.Jobs) != 0 {
		t.Fatalf("authenticated health = %+v, %v", status, err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("service shutdown=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("service did not stop")
	}
	if status := supervisor.Status(); status.Monitoring {
		t.Fatalf("stopped service still reports monitoring: %+v", status)
	}
}
