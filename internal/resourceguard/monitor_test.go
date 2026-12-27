package resourceguard

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeSampler struct {
	mu        sync.Mutex
	host      Host
	processes []Process
	lookup    map[int]Process
	resident  map[Identity]uint64
	err       error
}

func (f *fakeSampler) Lookup(_ context.Context, pid int) (Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return Process{}, false, f.err
	}
	if p, ok := f.lookup[pid]; ok {
		return p, true, nil
	}
	for _, p := range f.processes {
		if p.PID == pid {
			return p, true, nil
		}
	}
	return Process{}, false, nil
}

func (f *fakeSampler) Processes(context.Context) ([]Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Process(nil), f.processes...), f.err
}

func (f *fakeSampler) Resident(_ context.Context, id Identity) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.resident[id]
	if !ok {
		return 0, errors.New("unavailable")
	}
	return v, nil
}

func (f *fakeSampler) Host(context.Context) (Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.host, f.err
}

func TestMonitorCancelsOwnedGroupOnceAndRetainsAdmission(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{root, child}, resident: map[Identity]uint64{root.Identity: 4, child.Identity: 17}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	if err := m.Register("job", root, func(e Event) { events = append(events, e) }); err != nil {
		t.Fatal(err)
	}
	decision, err := m.Check(t.Context())
	if err != nil || decision.StopID != "job" || decision.Cause != CauseJobMemory {
		t.Fatalf("decision=%+v, err=%v", decision, err)
	}
	decision, err = m.Check(t.Context())
	if err != nil || decision.StopID != "" || !decision.BlockNew {
		t.Fatalf("stopping work was selected again: decision=%+v, err=%v", decision, err)
	}
	if len(events) != 1 || events[0].Bytes != 21 || events[0].Cause != CauseJobMemory {
		t.Fatalf("events=%+v", events)
	}
	if err := m.Register("job", root, func(Event) {}); err == nil {
		t.Fatal("an unfinished work identity was reused")
	}
	if gone, err := m.ConfirmStopped(t.Context(), "job"); err != nil || gone {
		t.Fatalf("live work was treated as stopped: gone=%t err=%v", gone, err)
	}
	s.mu.Lock()
	s.processes = nil
	s.mu.Unlock()
	if gone, err := m.ConfirmStopped(t.Context(), "job"); err != nil || !gone {
		t.Fatalf("work could not be removed after verified cleanup: gone=%t err=%v", gone, err)
	}
}

func TestMonitorKeepsAdmissionPausedUntilStoppedWorkIsConfirmed(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{root}, resident: map[Identity]uint64{root.Identity: 21}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Register("job", root, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.resident[root.Identity] = 1
	s.mu.Unlock()
	decision, err := m.Check(t.Context())
	if err != nil || !decision.BlockNew {
		t.Fatalf("admitted work while cleanup remained unconfirmed: %+v, %v", decision, err)
	}
}

func TestMonitorCanStopAnotherRunawayWhileFirstIsStopping(t *testing.T) {
	a := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	b := Process{Identity: Identity{PID: 200, Start: 2}, Group: 200}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{a, b}, resident: map[Identity]uint64{a.Identity: 21, b.Identity: 21}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	var stopped []string
	if err := m.Register("a", a, func(e Event) { stopped = append(stopped, e.ID) }); err != nil {
		t.Fatal(err)
	}
	if err := m.Register("b", b, func(e Event) { stopped = append(stopped, e.ID) }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(stopped) != 2 || stopped[0] != "a" || stopped[1] != "b" {
		t.Fatalf("stop requests = %v, want both workloads", stopped)
	}
}

func TestMonitorRequiresConsecutiveHealthySamplesBeforeResuming(t *testing.T) {
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := m.Check(t.Context()); err != nil || d.BlockNew {
		t.Fatalf("initial sample = %+v, %v", d, err)
	}
	s.mu.Lock()
	s.host.Pressure = PressureWarning
	s.mu.Unlock()
	if d, err := m.Check(t.Context()); err != nil || !d.BlockNew {
		t.Fatalf("pressure sample = %+v, %v", d, err)
	}
	s.mu.Lock()
	s.host.Pressure = PressureNormal
	s.mu.Unlock()
	if d, err := m.Check(t.Context()); err != nil || !d.BlockNew {
		t.Fatalf("first recovery sample = %+v, %v", d, err)
	}
	if d, err := m.Check(t.Context()); err != nil || d.BlockNew {
		t.Fatalf("second recovery sample = %+v, %v", d, err)
	}
}

func TestConfirmStoppedDoesNotTrustAnIncompleteProcessList(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{root}, resident: map[Identity]uint64{root.Identity: 1}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Register("job", root, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.processes = nil // an enumeration missed a still-running known process
	s.lookup = map[int]Process{root.PID: root}
	s.mu.Unlock()
	if gone, err := m.ConfirmStopped(t.Context(), "job"); err != nil || gone {
		t.Fatalf("missing live process treated as gone: gone=%t err=%v", gone, err)
	}
}

func TestMonitorPausesWhenAccountingIsUnavailable(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{root}, resident: map[Identity]uint64{}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	if err := m.Register("job", root, func(Event) { called = true }); err != nil {
		t.Fatal(err)
	}
	decision, err := m.Check(t.Context())
	if err != nil || !decision.BlockNew || !decision.Unknown || called {
		t.Fatalf("decision=%+v err=%v stop=%t", decision, err, called)
	}
	s.mu.Lock()
	s.err = errors.New("host measurement failed")
	s.mu.Unlock()
	if _, err := m.Check(t.Context()); err == nil {
		t.Fatal("unavailable sampler appeared healthy")
	}
}

func TestMonitorAccountsNestedWorkOnceAndStopsTheSpecificChild(t *testing.T) {
	parent := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 101}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{parent, child}, resident: map[Identity]uint64{parent.Identity: 5, child.Identity: 21}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 35, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	var stopped string
	if err := m.Register("parent", parent, func(e Event) { stopped = e.ID }); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterChild("child", "parent", child, func(e Event) { stopped = e.ID }); err != nil {
		t.Fatal(err)
	}
	decision, err := m.Check(t.Context())
	if err != nil || decision.Total != 26 || decision.StopID != "child" || stopped != "child" {
		t.Fatalf("decision=%+v err=%v stopped=%q", decision, err, stopped)
	}
}

func TestMonitorAggregatesCommandsOnlyWithinAuthenticatedScope(t *testing.T) {
	owner := Identity{PID: 100, Start: 1}
	a := Process{Identity: Identity{PID: 101, Start: 2}, Parent: owner.PID, Group: 101}
	b := Process{Identity: Identity{PID: 102, Start: 3}, Parent: owner.PID, Group: 102}
	scope := Scope{ID: "scope", Kind: ScopeSubagent}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 35, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	for _, sameOwner := range []bool{true, false} {
		s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
			processes: []Process{a, b}, resident: map[Identity]uint64{a.Identity: 11, b.Identity: 12}}
		m, err := NewMonitor(l, s)
		if err != nil {
			t.Fatal(err)
		}
		var event Event
		if err := m.RegisterOwnedScoped("a", a, scope, owner, func(e Event) { event = e }); err != nil {
			t.Fatal(err)
		}
		other := owner
		if !sameOwner {
			other = Identity{PID: 200, Start: 4}
		}
		if err := m.RegisterOwnedScoped("b", b, scope, other, func(e Event) { event = e }); err != nil {
			t.Fatal(err)
		}
		d, err := m.Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if sameOwner && (d.StopID != "b" || d.Cause != CauseJobMemory || event.Bytes != 23) {
			t.Fatalf("same owner decision=%+v event=%+v", d, event)
		}
		if !sameOwner && d.StopID != "" {
			t.Fatalf("scope labels crossed owners: decision=%+v", d)
		}
	}
}

func TestMonitorCountsEachAuthenticatedOwnerOnce(t *testing.T) {
	owner := Identity{PID: 100, Start: 1}
	a := Process{Identity: Identity{PID: 101, Start: 2}, Parent: owner.PID, Group: 101}
	b := Process{Identity: Identity{PID: 102, Start: 3}, Parent: owner.PID, Group: 102}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{a, b}, resident: map[Identity]uint64{owner: 5, a.Identity: 11, b.Identity: 12}}
	l := Limits{JobSoft: 15, JobHard: 30, TotalSoft: 35, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.EnableOwnerAccounting(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		id string
		p  Process
	}{{"a", a}, {"b", b}} {
		if err := m.RegisterOwnedScoped(item.id, item.p, Scope{ID: "scope", Kind: ScopeMain}, owner, func(Event) {}); err != nil {
			t.Fatal(err)
		}
	}
	decision, err := m.Check(t.Context())
	status := m.Status()
	if err != nil || decision.Total != 28 || status.OwnerCount != 1 || status.OwnerBytes != 5 || !status.OwnersKnown {
		t.Fatalf("decision=%+v status=%+v err=%v", decision, status, err)
	}
	s.mu.Lock()
	delete(s.resident, owner)
	s.mu.Unlock()
	decision, err = m.Check(t.Context())
	if err != nil || !decision.Unknown || !decision.BlockNew || m.Status().OwnersKnown {
		t.Fatalf("missing owner accounting: %+v err=%v", decision, err)
	}
}

func TestMonitorRefusesUnrelatedOverlappingScopes(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true},
		processes: []Process{root}, resident: map[Identity]uint64{root.Identity: 21}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	for _, id := range []string{"first", "second"} {
		if err := m.Register(id, root, func(Event) { called = true }); err != nil {
			t.Fatal(err)
		}
	}
	decision, err := m.Check(t.Context())
	if err == nil || !decision.Unknown || !decision.BlockNew || called {
		t.Fatalf("ambiguous ownership: decision=%+v err=%v called=%t", decision, err, called)
	}
}

func TestMonitorRunPausesAdmissionWhenItStops(t *testing.T) {
	s := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}}
	l := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if status := m.Status(); status.Monitoring || !status.ObservedAt.IsZero() {
		t.Fatalf("new monitor appeared active: %+v", status)
	}
	ctx, cancel := context.WithCancel(t.Context())
	observed := make(chan Decision, 1)
	done := make(chan error, 1)
	go func() {
		done <- m.Run(ctx, time.Hour, func(d Decision, _ error) { observed <- d })
	}()
	select {
	case d := <-observed:
		if d.BlockNew || d.Unknown {
			t.Fatalf("healthy observation: %+v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("monitor did not take its initial sample")
	}
	if status := m.Status(); !status.Monitoring || status.ObservedAt.IsZero() || status.Error != "" {
		t.Fatalf("running status = %+v", status)
	}
	if err := m.Run(t.Context(), time.Hour, nil); err == nil {
		t.Fatal("concurrent monitor loop was accepted")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("monitor shutdown = %v", err)
	}
	if status := m.Status(); status.Monitoring {
		t.Fatalf("stopped monitor appeared active: %+v", status)
	}
	acquire, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	if _, err := m.Acquire(acquire); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stopped monitor admitted work: %v", err)
	}
}
