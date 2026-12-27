package resourceguard

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPolicyReloadWaitsForActiveWork(t *testing.T) {
	old := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	desired := old
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}}
	m, err := NewMonitor(old, sampler)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPolicySource(func(uint64) (Limits, error) { return desired, nil }); err != nil {
		t.Fatal(err)
	}
	if d, err := m.Check(t.Context()); err != nil || d.BlockNew {
		t.Fatalf("initial sample=%+v err=%v", d, err)
	}
	lease, err := m.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	desired.JobSoft, desired.JobHard, desired.MaxJobs = 6, 10, 1
	if d, err := m.Check(t.Context()); err != nil || !d.BlockNew {
		t.Fatalf("pending sample=%+v err=%v", d, err)
	}
	status := m.Status()
	if !status.PolicyPending || status.Limits != old || status.RequestedLimits == nil || *status.RequestedLimits != desired {
		t.Fatalf("policy did not wait for active work: %+v", status)
	}
	// Status is a copy; a caller must not change the requested policy.
	status.RequestedLimits.MaxJobs = 9
	if got := m.Status().RequestedLimits.MaxJobs; got != 1 {
		t.Fatalf("status leaked mutable policy: %d", got)
	}
	m.admission.mu.Lock()
	paused, limit := m.admission.paused, m.admission.limit
	m.admission.mu.Unlock()
	if !paused || limit != old.MaxJobs {
		t.Fatalf("pending transition admitted work or changed limit: paused=%t limit=%d", paused, limit)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	type result struct {
		lease *Lease
		err   error
	}
	queued := make(chan result, 1)
	go func() {
		lease, err := m.Acquire(waitCtx)
		queued <- result{lease: lease, err: err}
	}()
	waitForAdmissionQueue(t, m.admission, 1)
	lease.Release()
	if d, err := m.Check(t.Context()); err != nil || !d.BlockNew {
		t.Fatalf("first new-policy sample=%+v err=%v", d, err)
	}
	status = m.Status()
	if status.PolicyPending || status.Limits != desired || status.RequestedLimits != nil {
		t.Fatalf("idle transition not applied: %+v", status)
	}
	select {
	case result := <-queued:
		if result.lease != nil {
			result.lease.Release()
		}
		t.Fatalf("queued command was released before the new policy stabilized: %+v", result)
	default:
	}
	if d, err := m.Check(t.Context()); err != nil || d.BlockNew {
		t.Fatalf("healthy new-policy hysteresis did not recover: %+v err=%v", d, err)
	}
	m.admission.mu.Lock()
	paused, limit = m.admission.paused, m.admission.limit
	m.admission.mu.Unlock()
	if paused || limit != desired.MaxJobs {
		t.Fatalf("new limit not active: paused=%t limit=%d", paused, limit)
	}
	select {
	case result := <-queued:
		if result.err != nil || result.lease == nil {
			t.Fatalf("queued command lost during policy change: %+v", result)
		}
		result.lease.Release()
	case <-waitCtx.Done():
		t.Fatal("queued command was not admitted after the new policy stabilized")
	}
}

func TestInvalidPolicyBlocksNewWorkButStillStopsOverLimitWork(t *testing.T) {
	root := Process{Identity: Identity{PID: 101, Start: 1}, Group: 101}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}, processes: []Process{root}, resident: map[Identity]uint64{root.Identity: 21}}
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	m, err := NewMonitor(limits, sampler)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPolicySource(func(uint64) (Limits, error) { return Limits{}, ErrInvalidConfig }); err != nil {
		t.Fatal(err)
	}
	var stopped int
	if err := m.Register("owned", root, func(Event) { stopped++ }); err != nil {
		t.Fatal(err)
	}
	d, err := m.Check(t.Context())
	if err != nil || !d.BlockNew || d.StopID != "owned" || stopped != 1 {
		t.Fatalf("invalid policy disabled old protection: %+v, stopped=%d err=%v", d, stopped, err)
	}
	status := m.Status()
	if !strings.Contains(status.PolicyError, ErrInvalidConfig.Error()) || status.Limits != limits || status.Ready {
		t.Fatalf("invalid policy status=%+v", status)
	}
}

func TestInvalidPolicyRejectsQueuedCommandWithoutLaunchingIt(t *testing.T) {
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	sampler := &fakeSampler{host: Host{Total: 100, Available: 80, Pressure: PressureNormal, PressureKnown: true}}
	m, err := NewMonitor(limits, sampler)
	if err != nil {
		t.Fatal(err)
	}
	var policyErr error
	if err := m.SetPolicySource(func(uint64) (Limits, error) { return limits, policyErr }); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, err := m.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	result := make(chan error, 1)
	go func() {
		lease, err := m.Acquire(t.Context())
		if lease != nil {
			lease.Release()
		}
		result <- err
	}()
	waitForAdmissionQueue(t, m.admission, 1)
	policyErr = ErrInvalidConfig
	if _, err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "command not started") {
			t.Fatalf("queued call error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("invalid policy left a command queued")
	}
	if active, waiting := m.admission.Counts(); active != 1 || waiting != 0 {
		t.Fatalf("reservation accounting active=%d waiting=%d", active, waiting)
	}
}

func waitForAdmissionQueue(t *testing.T, admission *Admission, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		_, waiting := admission.Counts()
		if waiting == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %d queued reservations, got %d", want, waiting)
		}
		runtime.Gosched()
	}
}
