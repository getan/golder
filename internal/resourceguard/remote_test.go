package resourceguard

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func newRemoteFixture(t *testing.T) (*Supervisor, *fakeSampler, Process, Process, net.Conn, <-chan error) {
	t.Helper()
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- serveRemoteAuthenticated(t.Context(), server, supervisor, owner.Identity, "test-token")
	}()
	return supervisor, sampler, owner, child, client, done
}

func TestRemoteSupervisorStopsOnlyBoundGroupAndReleasesAfterRecheck(t *testing.T) {
	supervisor, sampler, owner, child, conn, done := newRemoteFixture(t)
	scope := Scope{ID: "scope-1", Kind: ScopeSwarm, TaskID: "task-1", Attempt: 3, WorkerInstance: "instance-1"}
	work, err := newRemoteWorkUnverified(t.Context(), conn, "test-token", scope)
	if err != nil {
		t.Fatal(err)
	}
	var signals atomic.Int32
	if err := work.BindGroup(testGroupStopper(func(context.Context, bool) error {
		signals.Add(1)
		sampler.mu.Lock()
		sampler.processes = []Process{owner}
		sampler.mu.Unlock()
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := work.AttachPID(t.Context(), child.PID); err != nil {
		t.Fatal(err)
	}
	status := supervisor.Status()
	if len(status.Jobs) != 1 || status.Jobs[0].Scope != scope {
		t.Fatalf("resource status lost scope metadata: %+v", status)
	}
	status.Jobs[0].Scope.ID = "mutated"
	if supervisor.Status().Jobs[0].Scope.ID != scope.ID {
		t.Fatal("status snapshot mutated supervisor state")
	}
	started := false
	if err := work.Release(t.Context(), func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("release err=%v started=%t", err, started)
	}
	sampler.mu.Lock()
	sampler.resident[child.Identity] = 21
	sampler.mu.Unlock()
	if decision, err := supervisor.Check(t.Context()); err != nil || decision.Cause != CauseJobMemory {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	outcome := work.Stop(t.Context(), Event{})
	if signals.Load() != 1 || outcome.Event.Cause != CauseJobMemory || !outcome.Cleanup.Unknown {
		t.Fatalf("outcome=%+v signals=%d", outcome, signals.Load())
	}
	if active, _ := supervisor.monitor.admission.Counts(); active != 1 {
		t.Fatalf("reservation released before recheck: %d", active)
	}
	checked, err := work.RecheckCleanup(t.Context())
	if err != nil || !checked.Cleanup.KnownGone || checked.Cleanup.Unknown {
		t.Fatalf("recheck=%+v err=%v", checked, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not close")
	}
	if active, _ := supervisor.monitor.admission.Counts(); active != 0 {
		t.Fatalf("confirmed reservation remains: %d", active)
	}
}

func TestRemoteSupervisorQuarantinesDisconnectedOwner(t *testing.T) {
	supervisor, _, _, child, conn, done := newRemoteFixture(t)
	work, err := newRemoteWorkUnverified(t.Context(), conn, "test-token", Scope{})
	if err != nil {
		t.Fatal(err)
	}
	signals := make(chan bool, 2)
	if err := work.BindGroup(testGroupStopper(func(_ context.Context, force bool) error { signals <- force; return nil })); err != nil {
		t.Fatal(err)
	}
	if err := work.AttachPID(t.Context(), child.PID); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	_ = work.peer.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not quarantine the disconnected owner")
	}
	if active, _ := supervisor.monitor.admission.Counts(); active != 1 {
		t.Fatalf("disconnected owner released reservation: active=%d", active)
	}
	select {
	case force := <-signals:
		if force {
			t.Fatal("local cleanup skipped the graceful signal")
		}
	case <-time.After(time.Second):
		t.Fatal("local pinned-group cleanup did not start")
	}
}

func TestRemoteReservationCancellationDoesNotAdmitLater(t *testing.T) {
	supervisor, _, owner, _, conn, done := newRemoteFixture(t)
	first, err := supervisor.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := newRemoteWorkUnverified(ctx, conn, "test-token", Scope{}); err == nil {
		t.Fatal("canceled reservation was granted")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled reservation did not disconnect")
	}
	first.Stop(t.Context(), Event{})
	if active, waiting := supervisor.monitor.admission.Counts(); active != 0 || waiting != 0 {
		t.Fatalf("late reservation: active=%d waiting=%d", active, waiting)
	}
}

func TestRemoteReservationPersistsMarkerBeforeGrant(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}, processes: []Process{owner}}
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "guardian")
	journal, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- serveRemoteWithJournal(t.Context(), server, supervisor, owner.Identity, "test-token", journal)
	}()
	work, err := newRemoteWorkUnverified(t.Context(), client, "test-token", Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "active")); err != nil {
		t.Fatalf("reservation granted without durable marker: %v", err)
	}
	outcome := work.Stop(t.Context(), Event{})
	if !outcome.Cleanup.KnownGone || outcome.Cleanup.Unknown {
		t.Fatalf("unused reservation=%+v", outcome)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not close")
	}
	if _, err := os.Lstat(filepath.Join(dir, "active")); !os.IsNotExist(err) {
		t.Fatalf("confirmed reservation retained marker: %v", err)
	}
}
