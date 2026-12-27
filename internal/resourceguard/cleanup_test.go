package resourceguard

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type signalCall struct {
	id    Identity
	force bool
}

type fakeSignaler struct {
	mu    sync.Mutex
	calls []signalCall
	on    func(Identity, bool) error
}

func (f *fakeSignaler) Signal(_ context.Context, id Identity, force bool) error {
	f.mu.Lock()
	f.calls = append(f.calls, signalCall{id, force})
	f.mu.Unlock()
	if f.on != nil {
		return f.on(id, force)
	}
	return nil
}

func TestStopTracksOrphanAndEscalatesOnlyOwnedIdentities(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 2}, Parent: 100, Group: 100}
	stranger := Process{Identity: Identity{PID: 900, Start: 3}, Parent: 1, Group: 900}
	s := &fakeSampler{processes: []Process{root, child, stranger}}
	tree, err := NewTree(root.Identity, root.Group)
	if err != nil {
		t.Fatal(err)
	}
	signaler := &fakeSignaler{on: func(id Identity, force bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == root.Identity && !force {
			s.processes = []Process{{Identity: child.Identity, Parent: 1, Group: 100}, stranger}
		}
		if id == child.Identity && force {
			s.processes = []Process{stranger}
		}
		return nil
	}}
	result := stopKnown(t.Context(), tree, s, signaler, func(context.Context, time.Duration) error { return nil }, time.Millisecond)
	if !result.KnownGone || result.Unknown || !result.Estimated {
		t.Fatalf("cleanup = %+v", result)
	}
	if result.SignalsAttempted != len(signaler.calls) || result.SignalsDelivered != len(signaler.calls) {
		t.Fatalf("signal accounting = %+v, calls=%+v", result, signaler.calls)
	}
	var killedChild, killedStranger bool
	for _, c := range signaler.calls {
		killedChild = killedChild || (c.id == child.Identity && c.force)
		killedStranger = killedStranger || c.id == stranger.Identity
	}
	if !killedChild || killedStranger {
		t.Fatalf("signals = %+v", signaler.calls)
	}
}

func TestStopDoesNotSignalReusedOrUnobservedPID(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	tree, err := NewTree(root.Identity, root.Group)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSampler{processes: []Process{{Identity: Identity{PID: 100, Start: 99}, Group: 100}}}
	signaler := &fakeSignaler{}
	result := stopKnown(t.Context(), tree, s, signaler, func(context.Context, time.Duration) error { return nil }, time.Millisecond)
	if !result.Unknown || result.KnownGone || len(signaler.calls) != 0 {
		t.Fatalf("unattested root: result=%+v signals=%+v", result, signaler.calls)
	}
}

func TestStopReportsUnknownWhenSnapshotFails(t *testing.T) {
	root := Process{Identity: Identity{PID: 100, Start: 1}, Group: 100}
	tree, err := NewTree(root.Identity, root.Group)
	if err != nil {
		t.Fatal(err)
	}
	signaler := &fakeSignaler{}
	result := stopKnown(t.Context(), tree, &fakeSampler{err: errors.New("unavailable")}, signaler, func(context.Context, time.Duration) error { return nil }, time.Millisecond)
	if !result.Unknown || result.KnownGone || len(signaler.calls) != 0 {
		t.Fatalf("unknown snapshot: result=%+v signals=%+v", result, signaler.calls)
	}
}
