//go:build !windows

package execsess

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/getan/golder/internal/resourceguard"
)

type testLaunchGuard struct {
	mu         sync.Mutex
	attachErr  error
	releaseErr error
	released   bool
	stopped    bool
	completed  bool
}

type testGroupAnchor struct {
	interrupts int
}

func (*testGroupAnchor) SignalOwnedGroup(context.Context, bool) error { return nil }
func (*testGroupAnchor) verify() error                                { return nil }
func (a *testGroupAnchor) interrupt() error {
	a.interrupts++
	return nil
}
func (*testGroupAnchor) waitExit(context.Context) error { return nil }
func (*testGroupAnchor) reap() error                    { return nil }

func TestGuardedInterruptUsesPinnedGroup(t *testing.T) {
	guard := &testLaunchGuard{}
	anchor := &testGroupAnchor{}
	s := newSession("test", StartRequest{Guard: guard})
	s.groupAnchor = anchor
	s.pid = 999999999 // never a signal target in this test
	close(s.exitedCh)
	s.Interrupt()
	if anchor.interrupts != 1 || guard.stopped {
		t.Fatalf("interrupts=%d stopped=%t", anchor.interrupts, guard.stopped)
	}
	s.Interrupt()
	if !guard.stopped {
		t.Fatal("second interrupt did not request guarded cleanup")
	}
}

type failedExitAnchor struct{ testGroupAnchor }

func (*failedExitAnchor) waitExit(context.Context) error {
	return errors.New("observation unavailable")
}
func (*failedExitAnchor) reap() error {
	panic("an unobserved process must not be reaped")
}

func TestGuardedUnknownExitRemainsTracked(t *testing.T) {
	guard := &testLaunchGuard{}
	s := newSession("test", StartRequest{Guard: guard})
	s.groupAnchor = &failedExitAnchor{}
	s.reap(nil)
	snapshot := s.Snapshot()
	if snapshot.Status != StatusRunning || snapshot.Resource == nil || !snapshot.Resource.Cleanup.Unknown || !guard.stopped {
		t.Fatalf("unknown exit was not retained: %+v", snapshot)
	}
}

func (g *testLaunchGuard) AttachPID(_ context.Context, pid int) error {
	if pid <= 1 {
		return errors.New("invalid child")
	}
	return g.attachErr
}

func (g *testLaunchGuard) Release(_ context.Context, start func() error) error {
	g.mu.Lock()
	g.released = true
	g.mu.Unlock()
	if err := start(); err != nil {
		return err
	}
	return g.releaseErr
}

func (g *testLaunchGuard) Complete(context.Context) resourceguard.Outcome {
	g.mu.Lock()
	g.completed = true
	g.mu.Unlock()
	return resourceguard.Outcome{Cleanup: resourceguard.CleanupResult{KnownGone: true}}
}

func (g *testLaunchGuard) Stop(context.Context, resourceguard.Event) resourceguard.Outcome {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	return resourceguard.Outcome{}
}

func TestGuardedSessionFailsClosedOnAttachFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "started")
	guard := &testLaunchGuard{attachErr: errors.New("identity unavailable")}
	m := NewManager()
	_, err := m.Start(StartRequest{Argv: []string{"/bin/sh", "-c", `printf started > "$1"`, "test", file}, Guard: guard, Context: t.Context()})
	if err == nil {
		t.Fatal("guard attachment failure started a command")
	}
	var guarded *GuardedLaunchError
	if !errors.As(err, &guarded) || guarded.EffectUnknown {
		t.Fatalf("attachment failure classified incorrectly: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("command ran without attachment: %v", err)
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.released || !guard.stopped {
		t.Fatalf("guard state: %+v", guard)
	}
}

func TestGuardedSessionReportsUnknownAfterBarrierWrite(t *testing.T) {
	guard := &testLaunchGuard{releaseErr: errors.New("reply lost")}
	m := NewManager()
	_, err := m.Start(StartRequest{Argv: []string{"/bin/sh", "-c", "true"}, Guard: guard, Context: t.Context()})
	var guarded *GuardedLaunchError
	if !errors.As(err, &guarded) || !guarded.EffectUnknown {
		t.Fatalf("partial launch classified incorrectly: %v", err)
	}
}

func TestGuardedSessionCompletesAfterExit(t *testing.T) {
	guard := &testLaunchGuard{}
	m := NewManager()
	s, err := m.Start(StartRequest{Argv: []string{"/bin/sh", "-c", "printf ok"}, Guard: guard, Context: t.Context()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.KillAll)
	if !s.Wait(t.Context(), time.Second, WaitExit) {
		t.Fatal("guarded command did not complete")
	}
	snap := s.Snapshot()
	if snap.Resource == nil || !snap.Resource.Cleanup.KnownGone || snap.ExitCode != 0 {
		t.Fatalf("snapshot = %+v", snap)
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if !guard.released || !guard.completed || guard.stopped {
		t.Fatalf("guard state: %+v", guard)
	}
}
