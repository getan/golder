package browserpool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeOwnedView struct {
	state string
	err   error
	calls atomic.Int32
}

func (*fakeOwnedView) Owns() bool                       { return true }
func (*fakeOwnedView) KeepAlive(context.Context) func() { return func() {} }
func (v *fakeOwnedView) Release(context.Context) (string, error) {
	v.calls.Add(1)
	return v.state, v.err
}

func TestViewLeaseReleaseSharesOneOutcome(t *testing.T) {
	view := &fakeOwnedView{state: "closing"}
	var stopped atomic.Int32
	var inspections atomic.Int32
	lease := &ViewLease{view: view, stop: func() { stopped.Add(1) }, inspect: func(context.Context) (string, error) {
		if inspections.Add(1) == 1 {
			return "closing", nil
		}
		return "absent", nil
	}}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if result := lease.Release(ctx); result.State != ReleaseClosed || result.Err != nil {
				t.Errorf("release = %+v", result)
			}
		})
	}
	wg.Wait()
	if view.calls.Load() != 1 || stopped.Load() != 1 {
		t.Fatalf("release calls=%d stop=%d", view.calls.Load(), stopped.Load())
	}
}

func TestViewLeaseNeverRetriesUnknownOrTouchesReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, release, inspect string
		err                    error
		want                   ReleaseState
	}{
		{"detached", "detached", "", nil, ReleaseDetached},
		{"protected", "protected", "", nil, ReleaseProtected},
		{"busy", "busy", "", nil, ReleaseBusy},
		{"replaced", "closing", "replaced", nil, ReleaseReplaced},
		{"hub changed", "closing", "hub_changed", nil, ReleaseUnknown},
		{"lost response", "", "", errors.New("timeout"), ReleaseUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &fakeOwnedView{state: tc.release, err: tc.err}
			lease := &ViewLease{view: view, inspect: func(context.Context) (string, error) { return tc.inspect, nil }}
			for range 2 {
				if got := lease.Release(context.Background()); got.State != tc.want {
					t.Fatalf("release = %+v, want %s", got, tc.want)
				}
			}
			if view.calls.Load() != 1 {
				t.Fatalf("release retried %d times", view.calls.Load())
			}
		})
	}
}
