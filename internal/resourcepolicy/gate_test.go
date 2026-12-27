package resourcepolicy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSampler struct {
	mu    sync.Mutex
	hosts []Host
	errs  []error
	calls int
}

type samplerFunc func(context.Context) (Host, error)

func (f samplerFunc) Host(ctx context.Context) (Host, error) { return f(ctx) }

func (f *fakeSampler) Host(context.Context) (Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.calls
	f.calls++
	if len(f.errs) > 0 {
		if idx < len(f.errs) && f.errs[idx] != nil {
			return Host{}, f.errs[idx]
		}
	}
	if len(f.hosts) == 0 {
		return Host{}, errors.New("no sample")
	}
	if idx >= len(f.hosts) {
		idx = len(f.hosts) - 1
	}
	return f.hosts[idx], nil
}

func TestThresholdsScaleWithHostMemory(t *testing.T) {
	const mib = uint64(1 << 20)
	const gib = uint64(1 << 30)
	for _, tc := range []struct {
		total, wantWarning, wantCritical uint64
	}{
		{4 * gib, 512 * mib, 256 * mib},
		{16 * gib, 2 * gib, 1 * gib},
		{64 * gib, 4 * gib, 2 * gib},
	} {
		warning, critical := ThresholdsFor(tc.total)
		if warning != tc.wantWarning || critical != tc.wantCritical {
			t.Fatalf("total=%d thresholds=(%d,%d), want=(%d,%d)", tc.total, warning, critical, tc.wantWarning, tc.wantCritical)
		}
	}
}

func TestEvaluateClassifiesMemoryAndPressure(t *testing.T) {
	const gib = uint64(1 << 30)
	const total = 16 * gib
	for _, tc := range []struct {
		name string
		host Host
		want Level
	}{
		{"normal", Host{Total: total, Available: 8 * gib, Pressure: PressureNormal, PressureKnown: true}, LevelNormal},
		{"warning floor", Host{Total: total, Available: 1536 << 20, Pressure: PressureNormal, PressureKnown: true}, LevelWarning},
		{"warning pressure", Host{Total: total, Available: 8 * gib, Pressure: PressureWarning, PressureKnown: true}, LevelWarning},
		{"critical floor", Host{Total: total, Available: 768 << 20, Pressure: PressureNormal, PressureKnown: true}, LevelCritical},
		{"critical pressure", Host{Total: total, Available: 8 * gib, Pressure: PressureCritical, PressureKnown: true}, LevelCritical},
		{"unknown pressure fails open as warning", Host{Total: total, Available: 8 * gib, Pressure: PressureUnknown}, LevelWarning},
		{"invalid sample", Host{Total: total, Available: total + 1, Pressure: PressureNormal, PressureKnown: true}, LevelUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(tc.host).Level; got != tc.want {
				t.Fatalf("level=%s want=%s", got, tc.want)
			}
		})
	}
}

func TestGateWarningAlertsAndContinues(t *testing.T) {
	const gib = uint64(1 << 30)
	sampler := &fakeSampler{hosts: []Host{{Total: 16 * gib, Available: 1536 << 20, Pressure: PressureWarning, PressureKnown: true}}}
	gate := &Gate{Sampler: sampler}
	var notices []string
	if err := gate.Acquire(t.Context(), "worker alpha", func(msg string) { notices = append(notices, msg) }); err != nil {
		t.Fatal(err)
	}
	if sampler.calls != 1 || len(notices) != 1 || !strings.Contains(notices[0], "resource warning") || !strings.Contains(notices[0], "continuing worker alpha") {
		t.Fatalf("calls=%d notices=%v", sampler.calls, notices)
	}
}

func TestGateCriticalQueuesUntilRecovery(t *testing.T) {
	const gib = uint64(1 << 30)
	sampler := &fakeSampler{hosts: []Host{
		{Total: 16 * gib, Available: 512 << 20, Pressure: PressureCritical, PressureKnown: true},
		{Total: 16 * gib, Available: 512 << 20, Pressure: PressureCritical, PressureKnown: true},
		{Total: 16 * gib, Available: 8 * gib, Pressure: PressureNormal, PressureKnown: true},
	}}
	gate := &Gate{Sampler: sampler, PollInterval: time.Millisecond, MaxWait: time.Second}
	var notices []string
	if err := gate.Acquire(t.Context(), "sub-agent task", func(msg string) { notices = append(notices, msg) }); err != nil {
		t.Fatal(err)
	}
	if sampler.calls != 3 || len(notices) < 2 || !strings.Contains(notices[0], "resource queue") || !strings.Contains(notices[len(notices)-1], "resumed") {
		t.Fatalf("calls=%d notices=%v", sampler.calls, notices)
	}
}

func TestGateCriticalTimeout(t *testing.T) {
	const gib = uint64(1 << 30)
	host := Host{Total: 16 * gib, Available: 512 << 20, Pressure: PressureCritical, PressureKnown: true}
	sampler := &fakeSampler{hosts: []Host{host}}
	gate := &Gate{Sampler: sampler, PollInterval: time.Millisecond, MaxWait: 5 * time.Millisecond}
	err := gate.Acquire(t.Context(), "worker beta", nil)
	if err == nil || !strings.Contains(err.Error(), "not started after") || !strings.Contains(err.Error(), "worker beta") {
		t.Fatalf("timeout err=%v", err)
	}
}

func TestGateCancellationWhileQueued(t *testing.T) {
	const gib = uint64(1 << 30)
	host := Host{Total: 16 * gib, Available: 512 << 20, Pressure: PressureCritical, PressureKnown: true}
	sampler := &fakeSampler{hosts: []Host{host}}
	gate := &Gate{Sampler: sampler, PollInterval: time.Hour, MaxWait: time.Hour}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := gate.Acquire(ctx, "worker gamma", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err=%v", err)
	}
}

func TestGateSampleFailureFailsOpenWithWarning(t *testing.T) {
	sampler := &fakeSampler{errs: []error{errors.New("sample broke")}}
	gate := &Gate{Sampler: sampler}
	var notices []string
	if err := gate.Acquire(t.Context(), "worker delta", func(msg string) { notices = append(notices, msg) }); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "resource warning") || !strings.Contains(notices[0], "continuing worker delta") {
		t.Fatalf("notices=%v", notices)
	}
}

func TestGateCanceledContextDoesNotStartWhenSampleFails(t *testing.T) {
	gate := &Gate{Sampler: samplerFunc(func(context.Context) (Host, error) {
		return Host{}, errors.New("sample broke")
	})}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := gate.Acquire(ctx, "worker canceled", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sample error=%v", err)
	}
}

func TestGateQueuedDeadlineDoesNotFailOpen(t *testing.T) {
	const gib = uint64(1 << 30)
	host := Host{Total: 16 * gib, Available: 512 << 20, Pressure: PressureCritical, PressureKnown: true}
	calls := 0
	gate := &Gate{
		PollInterval: time.Millisecond,
		MaxWait:      10 * time.Millisecond,
		Sampler: samplerFunc(func(ctx context.Context) (Host, error) {
			calls++
			if calls == 1 {
				return host, nil
			}
			<-ctx.Done()
			return Host{}, ctx.Err()
		}),
	}
	err := gate.Acquire(t.Context(), "worker stalled", nil)
	if err == nil || !strings.Contains(err.Error(), "not started after") {
		t.Fatalf("deadline err=%v", err)
	}
}
