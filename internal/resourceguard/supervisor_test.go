package resourceguard

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestSupervisorStopsOverBudgetChildAndReleasesOnlyAfterCleanup(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	signaler := &fakeSignaler{on: func(id Identity, _ bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == child.Identity {
			s.processes = []Process{owner}
		}
		return nil
	}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, signaler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.resident[child.Identity] = 21
	s.mu.Unlock()
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-work.Done():
		if outcome.Event.Cause != CauseJobMemory || !outcome.Cleanup.KnownGone || !outcome.EffectUnknown {
			t.Fatalf("outcome=%+v", outcome)
		}
	case <-time.After(time.Second):
		t.Fatal("over-budget work was not stopped")
	}
	if active, waiting := sup.monitor.admission.Counts(); active != 0 || waiting != 0 {
		t.Fatalf("confirmed cleanup retained admission: active=%d waiting=%d", active, waiting)
	}
}

func TestSupervisorDoesNotReleaseUnknownCleanup(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, &fakeSignaler{}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	outcome := work.Stop(t.Context(), Event{Cause: CauseJobMemory})
	if outcome.Cleanup.KnownGone || !outcome.EffectUnknown {
		t.Fatalf("live child reported clean: %+v", outcome)
	}
	if active, _ := sup.monitor.admission.Counts(); active != 1 {
		t.Fatalf("unconfirmed cleanup released the slot: %d", active)
	}
	s.mu.Lock()
	s.processes = []Process{owner}
	s.mu.Unlock()
	rechecked, err := work.RecheckCleanup(t.Context())
	if err != nil || !rechecked.Cleanup.KnownGone || rechecked.Cleanup.Unknown {
		t.Fatalf("cleanup recheck = %+v, %v", rechecked, err)
	}
	if active, _ := sup.monitor.admission.Counts(); active != 0 {
		t.Fatalf("confirmed cleanup retained %d admission slots", active)
	}
}

func TestSupervisorConcurrentStopIsOnce(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	signaler := &fakeSignaler{on: func(id Identity, _ bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == child.Identity {
			s.processes = []Process{owner}
		}
		return nil
	}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, signaler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { work.Stop(context.Background(), Event{Cause: CauseJobMemory}) })
	}
	wg.Wait()
	if got := len(signaler.calls); got != 1 {
		t.Fatalf("signals = %d, want one", got)
	}
}

func TestSupervisorDoesNotReleaseStoppedOrReusedWork(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	signaler := &fakeSignaler{on: func(id Identity, _ bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == child.Identity {
			s.processes = []Process{owner}
		}
		return nil
	}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, signaler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	work.Stop(t.Context(), Event{Cause: CauseJobMemory})
	ran := false
	if err := work.Release(t.Context(), func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("stopped work was released: err=%v ran=%t", err, ran)
	}
}

func TestSupervisorCompletesOnlyAfterObservedChildExit(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, &fakeSignaler{}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.processes = []Process{owner}
	s.mu.Unlock()
	out := work.Complete(t.Context())
	if !out.Cleanup.KnownGone || out.Cleanup.Unknown || out.EffectUnknown {
		t.Fatalf("normal completion = %+v", out)
	}
	if active, _ := sup.monitor.admission.Counts(); active != 0 {
		t.Fatalf("completion retained %d admission slots", active)
	}
}

func TestSupervisorCompletionPreservesConcurrentResourceEvidence(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewSupervisor(l, s, &fakeSignaler{}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	work.resource.Store(&Event{Cause: CauseJobMemory, Bytes: 21, Limit: 20})
	s.mu.Lock()
	s.processes = []Process{owner}
	s.mu.Unlock()
	out := work.Complete(t.Context())
	if out.Event.Cause != CauseJobMemory || !out.EffectUnknown || !out.Cleanup.KnownGone {
		t.Fatalf("lost resource evidence: %+v", out)
	}
}

type testGroupStopper func(context.Context, bool) error

func (f testGroupStopper) SignalOwnedGroup(ctx context.Context, force bool) error {
	return f(ctx, force)
}

func TestGroupSupervisorRequiresPinnedAnchor(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewGroupSupervisor(l, s, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err == nil {
		t.Fatal("unanchored work was accepted")
	}
	var signals int
	if err := work.BindGroup(testGroupStopper(func(context.Context, bool) error {
		signals++
		s.mu.Lock()
		s.processes = []Process{owner}
		s.mu.Unlock()
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	if err := work.Release(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	outcome := work.Stop(t.Context(), Event{Cause: CauseJobMemory})
	if signals != 1 || !outcome.Cleanup.KnownGone || !outcome.Cleanup.Unknown {
		t.Fatalf("signals=%d outcome=%+v", signals, outcome)
	}
	if active, _ := sup.monitor.admission.Counts(); active != 1 {
		t.Fatalf("group reservation released before recheck: %d", active)
	}
	if checked, err := work.RecheckCleanup(t.Context()); err != nil || !checked.Cleanup.KnownGone || checked.Cleanup.Unknown {
		t.Fatalf("group recheck=%+v err=%v", checked, err)
	}
}

func TestQuarantinedGroupNeverReleasesItsReservation(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{owner, child}, resident: map[Identity]uint64{child.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewGroupSupervisor(l, s, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.BindGroup(testGroupStopper(func(context.Context, bool) error {
		s.mu.Lock()
		s.processes = []Process{owner}
		s.mu.Unlock()
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := work.Attach(t.Context(), child.Identity, true); err != nil {
		t.Fatal(err)
	}
	work.Quarantine()
	out := work.Stop(t.Context(), Event{})
	if !out.Cleanup.Unknown {
		t.Fatalf("quarantined cleanup appeared confirmed: %+v", out)
	}
	if _, err := work.RecheckCleanup(t.Context()); err == nil {
		t.Fatal("quarantined work was released by a recheck")
	}
	if active, _ := sup.monitor.admission.Counts(); active != 1 {
		t.Fatalf("quarantined reservation was released: %d", active)
	}
}

func TestQuarantinedUnattachedWorkKeepsReservation(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}, processes: []Process{owner}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sup, err := NewGroupSupervisor(l, s, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := sup.Acquire(t.Context(), owner.Identity)
	if err != nil {
		t.Fatal(err)
	}
	work.Quarantine()
	if out := work.Stop(t.Context(), Event{}); !out.Cleanup.Unknown {
		t.Fatalf("quarantined work appeared safe: %+v", out)
	}
	if active, _ := sup.monitor.admission.Counts(); active != 1 {
		t.Fatalf("quarantined reservation was released: %d", active)
	}
}
