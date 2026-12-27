package resourceguard

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAdmissionFIFOAndCancellation(t *testing.T) {
	a := NewAdmission(1)
	first, err := a.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := make(chan error, 1)
	go func() { _, err := a.Acquire(canceledCtx); canceled <- err }()
	waitForQueue(t, a, 1)
	next := make(chan *Lease, 1)
	go func() { lease, _ := a.Acquire(t.Context()); next <- lease }()
	waitForQueue(t, a, 2)
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter: %v", err)
	}
	first.Release()
	select {
	case lease := <-next:
		if lease == nil {
			t.Fatal("next waiter was not admitted")
		}
		lease.Release()
		lease.Release() // idempotent
	case <-time.After(time.Second):
		t.Fatal("next waiter never admitted")
	}
	if active, waiting := a.Counts(); active != 0 || waiting != 0 {
		t.Fatalf("leaked admission state: active=%d waiting=%d", active, waiting)
	}
}

func TestAdmissionPauseDoesNotStartQueuedWork(t *testing.T) {
	a := NewAdmission(1)
	a.SetPaused(true)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { _, err := a.Acquire(ctx); result <- err }()
	waitForQueue(t, a, 1)
	if active, _ := a.Counts(); active != 0 {
		t.Fatal("paused admission started work")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled paused waiter: %v", err)
	}
	a.SetPaused(false)
	lease, err := a.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
}

func waitForQueue(t *testing.T, a *Admission, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, waiting := a.Counts(); waiting == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue did not reach %d", want)
}
