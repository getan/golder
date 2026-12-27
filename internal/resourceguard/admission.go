package resourceguard

import (
	"context"
	"slices"
	"sync"
)

// Admission is a cancelable FIFO for external work. Pausing never cancels
// already admitted work and cannot grant a slot after its caller cancels.
type Admission struct {
	mu      sync.Mutex
	limit   int
	active  int
	paused  bool
	waiters []*waiter
}

type waiter struct {
	ready   chan struct{}
	granted bool
	err     error
}

// Lease represents one admitted job; Release is idempotent.
type Lease struct {
	once sync.Once
	a    *Admission
}

func NewAdmission(limit int) *Admission {
	return &Admission{limit: max(1, limit)}
}

func (a *Admission) Acquire(ctx context.Context) (*Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &waiter{ready: make(chan struct{})}
	a.mu.Lock()
	a.waiters = append(a.waiters, w)
	a.grantLocked()
	a.mu.Unlock()
	select {
	case <-w.ready:
		if w.err != nil {
			return nil, w.err
		}
		lease := &Lease{a: a}
		if err := ctx.Err(); err != nil {
			lease.Release()
			return nil, err
		}
		return lease, nil
	case <-ctx.Done():
		a.mu.Lock()
		if w.granted {
			a.active--
		} else {
			for i, pending := range a.waiters {
				if pending == w {
					a.waiters = slices.Delete(a.waiters, i, i+1)
					break
				}
			}
		}
		a.grantLocked()
		a.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (a *Admission) SetPaused(paused bool) {
	a.mu.Lock()
	a.paused = paused
	a.grantLocked()
	a.mu.Unlock()
}

// rejectWaiters fails queued, not-yet-launched calls when configuration is
// invalid. A caller can fix the policy and explicitly issue a new call; no
// command has run and no call is automatically replayed.
func (a *Admission) rejectWaiters(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paused = true
	for _, w := range a.waiters {
		w.err = err
		close(w.ready)
	}
	a.waiters = nil
}

// reconfigureWhenIdle atomically pauses admission before checking the active
// count, so no launch can race a policy transition. Existing waiters stay
// queued and are released only after the new policy is sampled.
func (a *Admission) reconfigureWhenIdle(limit int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paused = true
	if a.active != 0 {
		return false
	}
	a.limit = limit
	return true
}

func (a *Admission) Counts() (active, waiting int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active, len(a.waiters)
}

func (a *Admission) grantLocked() {
	for !a.paused && a.active < a.limit && len(a.waiters) > 0 {
		w := a.waiters[0]
		a.waiters[0] = nil
		a.waiters = a.waiters[1:]
		w.granted = true
		a.active++
		close(w.ready)
	}
}

func (l *Lease) Release() {
	if l == nil || l.a == nil {
		return
	}
	l.once.Do(func() {
		l.a.mu.Lock()
		l.a.active--
		l.a.grantLocked()
		l.a.mu.Unlock()
	})
}
