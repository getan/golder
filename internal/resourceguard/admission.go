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
