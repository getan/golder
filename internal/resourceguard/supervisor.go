package resourceguard

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Supervisor coordinates attested workloads in one policy instance. A host
// transport must authenticate its callers and arrange a shared instance before
// claiming machine-wide or independent-process protection.
type Supervisor struct {
	monitor      *Monitor
	sampler      Sampler
	signaler     Signaler
	grace        time.Duration
	requireGroup bool
}

func NewSupervisor(l Limits, sampler Sampler, signaler Signaler, grace time.Duration) (*Supervisor, error) {
	if signaler == nil || grace <= 0 {
		return nil, fmt.Errorf("resourceguard: signaler and positive cleanup grace are required")
	}
	if capable, ok := signaler.(interface{ Ready() error }); ok {
		if err := capable.Ready(); err != nil {
			return nil, err
		}
	}
	monitor, err := NewMonitor(l, sampler)
	if err != nil {
		return nil, err
	}
	return &Supervisor{monitor: monitor, sampler: sampler, signaler: signaler, grace: grace}, nil
}

// NewGroupSupervisor requires every launched work item to bind an independently
// pinned group before execution. The host must supply a trusted OS-backed group.
func NewGroupSupervisor(l Limits, sampler Sampler, grace time.Duration) (*Supervisor, error) {
	if grace <= 0 {
		return nil, fmt.Errorf("resourceguard: positive cleanup grace is required")
	}
	monitor, err := NewMonitor(l, sampler)
	if err != nil {
		return nil, err
	}
	return &Supervisor{monitor: monitor, sampler: sampler, grace: grace, requireGroup: true}, nil
}

func (s *Supervisor) Check(ctx context.Context) (Decision, error) { return s.monitor.Check(ctx) }

func (s *Supervisor) Status() Status { return s.monitor.Status() }

func (s *Supervisor) EnableOwnerAccounting() error { return s.monitor.EnableOwnerAccounting() }

func (s *Supervisor) SetPolicySource(load func(uint64) (Limits, error)) error {
	return s.monitor.SetPolicySource(load)
}

// Run must be owned by a host lifecycle, not by an individual model turn.
func (s *Supervisor) Run(ctx context.Context, interval time.Duration, report func(Decision, error)) error {
	return s.monitor.Run(ctx, interval, report)
}

// Work is a resource reservation tied to one authenticated launching process.
// Its opaque ID is correlation data; it is not an authority to control a PID.
type Work struct {
	supervisor *Supervisor
	owner      Identity
	lease      *Lease
	id         string
	scope      Scope

	mu          sync.Mutex
	attached    bool
	attempted   bool
	released    bool
	stopping    bool
	quarantined bool
	child       Identity
	ownGroup    bool
	group       GroupStopper
	outcome     Outcome
	stopOnce    sync.Once
	stopDone    chan struct{}
	done        chan Outcome
	resource    atomic.Pointer[Event]
	recheckMu   sync.Mutex
}

// GroupStopper is supplied by trusted launch code while its group identity is
// pinned. It must reject signals after the pinned leader can be reused.
type GroupStopper interface {
	SignalOwnedGroup(context.Context, bool) error
}

func (w *Work) RequiresGroupAnchor() bool { return w.supervisor.requireGroup }

// Quarantine retains the reservation when the launcher's OS ownership or
// process-exit observation becomes uncertain. It never grants authority.
func (w *Work) Quarantine() {
	w.mu.Lock()
	w.quarantined = true
	w.mu.Unlock()
}

func (w *Work) releaseIfSafe() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.quarantined {
		return false
	}
	w.lease.Release()
	return true
}

func (w *Work) BindGroup(group GroupStopper) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.supervisor.requireGroup || group == nil || w.attempted || w.stopping || w.quarantined || w.group != nil {
		return fmt.Errorf("resourceguard: group anchor cannot be bound")
	}
	w.group = group
	return nil
}

// Outcome is the terminal result of a resource stop. Cleanup is sampled on
// platforms without kernel grouping; EffectUnknown forbids an automatic replay.
type Outcome struct {
	Event         Event
	Cleanup       CleanupResult
	EffectUnknown bool
}

// Acquire verifies the authenticated owner before and after waiting. A caller
// must arrange security review at the actual execution boundary after any wait.
func (s *Supervisor) Acquire(ctx context.Context, owner Identity) (*Work, error) {
	return s.AcquireScoped(ctx, owner, Scope{})
}

// AcquireScoped attaches bounded correlation labels, never process authority.
func (s *Supervisor) AcquireScoped(ctx context.Context, owner Identity, scope Scope) (*Work, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if err := s.verifyOwner(ctx, owner); err != nil {
		return nil, err
	}
	lease, err := s.monitor.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.verifyOwner(ctx, owner); err != nil {
		lease.Release()
		return nil, err
	}
	return &Work{supervisor: s, owner: owner, lease: lease, id: rand.Text(), scope: scope, stopDone: make(chan struct{}), done: make(chan Outcome, 1)}, nil
}

func (s *Supervisor) verifyOwner(ctx context.Context, owner Identity) error {
	if owner.PID <= 1 || owner.Start == 0 {
		return fmt.Errorf("resourceguard: invalid authenticated owner")
	}
	p, exists, err := s.sampler.Lookup(ctx, owner.PID)
	if err != nil || !exists || p.Identity != owner {
		return fmt.Errorf("resourceguard: authenticated owner is unavailable")
	}
	return nil
}

// Attach must run while the trusted launcher holds the child before its real
// command executes. If attachment is uncertain the reservation is retained;
// a caller must never assume that an unverified child is safe to signal.
func (w *Work) Attach(ctx context.Context, child Identity, ownGroup bool) error {
	w.mu.Lock()
	if w.stopping || w.attached || w.attempted || w.quarantined {
		w.mu.Unlock()
		return fmt.Errorf("resourceguard: work is not attachable")
	}
	if w.supervisor.requireGroup && (w.group == nil || !ownGroup) {
		w.mu.Unlock()
		return fmt.Errorf("resourceguard: pinned group anchor is required")
	}
	w.attempted = true
	proc, err := VerifyDirectChild(ctx, w.supervisor.sampler, w.owner, child, ownGroup)
	if err != nil {
		w.mu.Unlock()
		return err
	}
	err = w.supervisor.monitor.RegisterOwnedScoped(w.id, proc, w.scope, w.owner, func(event Event) {
		// The monitor must never block on process cleanup or depend on an agent's
		// context. The stop is idempotent and bound to this exact work object.
		evidence := event
		w.resource.CompareAndSwap(nil, &evidence)
		go func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			w.Stop(cleanup, event)
		}()
	})
	if err != nil {
		w.mu.Unlock()
		return err
	}
	w.attached = true
	w.child, w.ownGroup = child, ownGroup
	w.mu.Unlock()
	decision, err := w.supervisor.monitor.Check(ctx)
	if err != nil || decision.Unknown || decision.BlockNew {
		// The caller must not release its execution barrier on this return.
		return fmt.Errorf("resourceguard: work not released: observation or capacity unavailable")
	}
	w.mu.Lock()
	stopping := w.stopping
	w.mu.Unlock()
	if stopping {
		return fmt.Errorf("resourceguard: work stopped before release")
	}
	return nil
}

// AttachPID resolves a freshly launched direct child's OS identity before
// attaching it. The PID must come from the trusted launcher's process handle.
func (w *Work) AttachPID(ctx context.Context, pid int) error {
	p, exists, err := w.supervisor.sampler.Lookup(ctx, pid)
	if err != nil || !exists || p.PID != pid || p.Start == 0 {
		return fmt.Errorf("resourceguard: launched child identity unavailable")
	}
	return w.Attach(ctx, p.Identity, true)
}

// Release executes the trusted launcher's one-shot barrier callback only while
// the reservation remains live and its child identity still matches. The
// caller is responsible for revalidating authorization before invoking it.
// If the callback fails, its effects are unknown and it must not be replayed.
func (w *Work) Release(ctx context.Context, start func() error) error {
	if start == nil {
		return fmt.Errorf("resourceguard: launch barrier is required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.attached || w.stopping || w.released || w.quarantined || w.supervisor.requireGroup && w.group == nil {
		return fmt.Errorf("resourceguard: work is not releasable")
	}
	if _, err := VerifyDirectChild(ctx, w.supervisor.sampler, w.owner, w.child, w.ownGroup); err != nil {
		return err
	}
	decision, err := w.supervisor.monitor.Check(ctx)
	if err != nil || decision.Unknown || decision.BlockNew {
		return fmt.Errorf("resourceguard: work not released: observation or capacity unavailable")
	}
	// Mark before invoking the callback: a partial write has unknown effects.
	w.released = true
	if err := start(); err != nil {
		return fmt.Errorf("resourceguard: launch barrier failed; execution state is unknown: %w", err)
	}
	return nil
}

// Stop performs one bounded stop. Repeated calls share the first outcome; they
// cannot resend the user's command. Unconfirmed cleanup retains the slot.
func (w *Work) Stop(ctx context.Context, event Event) Outcome {
	w.stopOnce.Do(func() {
		if evidence := w.resource.Load(); evidence != nil {
			event = *evidence
		}
		w.mu.Lock()
		w.stopping = true
		attached, attempted, released := w.attached, w.attempted, w.released
		w.mu.Unlock()
		out := Outcome{Event: event, EffectUnknown: released || attempted && !attached}
		switch {
		case attached:
			out.Cleanup = w.supervisor.monitor.StopKnown(ctx, w.id, w.stopSignaler(), w.supervisor.grace)
			if w.supervisor.requireGroup {
				// The group leader remains pinned until the launcher reaps it.
				// Only a subsequent observation can release the reservation.
				out.Cleanup.Unknown = true
			} else if out.Cleanup.KnownGone && !out.Cleanup.Unknown {
				gone, err := w.supervisor.monitor.ConfirmStopped(ctx, w.id)
				if err == nil && gone {
					out.Cleanup.Unknown = !w.releaseIfSafe()
				} else {
					out.Cleanup.Unknown = true
					if err != nil {
						out.Cleanup.Errors = append(out.Cleanup.Errors, err.Error())
					}
				}
			}
		case attempted:
			// There may be an unverified child. Neither a guessed signal nor a
			// released global reservation is justified by that uncertainty.
			out.Cleanup = CleanupResult{Unknown: true, Estimated: true}
		default:
			out.Cleanup = CleanupResult{KnownGone: true}
			out.Cleanup.Unknown = !w.releaseIfSafe()
		}
		if evidence := w.resource.Load(); evidence != nil {
			out.Event = *evidence
			out.EffectUnknown = true
		}
		w.mu.Lock()
		w.outcome = out
		w.mu.Unlock()
		w.done <- out
		close(w.done)
		close(w.stopDone)
	})
	<-w.stopDone
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.outcome
}

// Complete is for the trusted launcher after its command exited normally. It
// retains the reservation if accounting is unknown, and stops any previously
// observed descendants that outlived the command before releasing the slot.
func (w *Work) Complete(ctx context.Context) Outcome {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.stopping = true
		attached, attempted := w.attached, w.attempted
		w.mu.Unlock()
		out := Outcome{}
		switch {
		case attached:
			if w.supervisor.requireGroup {
				out.EffectUnknown = true
				out.Cleanup = w.supervisor.monitor.StopKnown(ctx, w.id, w.stopSignaler(), w.supervisor.grace)
				out.Cleanup.Unknown = true
				break
			}
			gone, err := w.supervisor.monitor.ConfirmStopped(ctx, w.id)
			if err != nil {
				out.Cleanup = CleanupResult{Unknown: true, Estimated: true, Errors: []string{err.Error()}}
				out.EffectUnknown = true
			} else if gone {
				out.Cleanup = CleanupResult{KnownGone: true, Estimated: true}
				out.Cleanup.Unknown = !w.releaseIfSafe()
			} else {
				out.EffectUnknown = true
				out.Cleanup = w.supervisor.monitor.StopKnown(ctx, w.id, w.stopSignaler(), w.supervisor.grace)
				if out.Cleanup.KnownGone && !out.Cleanup.Unknown {
					if confirmed, err := w.supervisor.monitor.ConfirmStopped(ctx, w.id); err == nil && confirmed {
						out.Cleanup.Unknown = !w.releaseIfSafe()
					} else {
						out.Cleanup.Unknown = true
						if err != nil {
							out.Cleanup.Errors = append(out.Cleanup.Errors, err.Error())
						}
					}
				}
			}
		case attempted:
			out.Cleanup, out.EffectUnknown = CleanupResult{Unknown: true, Estimated: true}, true
		default:
			out.Cleanup = CleanupResult{KnownGone: true}
			out.Cleanup.Unknown = !w.releaseIfSafe()
		}
		if evidence := w.resource.Load(); evidence != nil {
			out.Event = *evidence
			out.EffectUnknown = true
		}
		w.mu.Lock()
		w.outcome = out
		w.mu.Unlock()
		w.done <- out
		close(w.done)
		close(w.stopDone)
	})
	<-w.stopDone
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.outcome
}

// RecheckCleanup only observes an already-stopped workload; it never resends a
// signal or replays a command. A reservation is released only after a fresh
// observation confirms that every attested identity has exited.
func (w *Work) RecheckCleanup(ctx context.Context) (Outcome, error) {
	select {
	case <-w.stopDone:
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	}
	w.recheckMu.Lock()
	defer w.recheckMu.Unlock()
	w.mu.Lock()
	out, attached, quarantined := w.outcome, w.attached, w.quarantined
	w.mu.Unlock()
	if quarantined {
		return out, fmt.Errorf("resourceguard: process ownership is quarantined")
	}
	if out.Cleanup.KnownGone && !out.Cleanup.Unknown {
		return out, nil
	}
	if !attached {
		return out, fmt.Errorf("resourceguard: unverified child cannot be rechecked as owned work")
	}
	gone, err := w.supervisor.monitor.ConfirmStopped(ctx, w.id)
	if err != nil {
		return out, err
	}
	if !gone {
		return out, nil
	}
	out.Cleanup.KnownGone, out.Cleanup.Unknown = true, false
	out.Cleanup.Remaining = nil
	w.mu.Lock()
	if w.quarantined {
		w.mu.Unlock()
		out.Cleanup.Unknown = true
		return out, fmt.Errorf("resourceguard: process ownership is quarantined")
	}
	w.lease.Release()
	w.outcome = out
	w.mu.Unlock()
	return out, nil
}

// Done delivers one terminal stop outcome. A consumer must not treat a
// closed channel as proof of cleanup without inspecting the delivered result.
func (w *Work) Done() <-chan Outcome { return w.done }

func (w *Work) stopSignaler() Signaler {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.group != nil {
		return anchoredGroupSignaler{root: w.child, group: w.group}
	}
	return w.supervisor.signaler
}

type anchoredGroupSignaler struct {
	root  Identity
	group GroupStopper
}

func (s anchoredGroupSignaler) Signal(ctx context.Context, id Identity, force bool) error {
	if id != s.root {
		return fmt.Errorf("resourceguard: descendant cleanup is not individually attested")
	}
	return s.group.SignalOwnedGroup(ctx, force)
}
