package resourceguard

import (
	"context"
	"time"
)

// Signaler is an OS adapter that checks the supplied identity against the
// current process at signal time. It must not interpret a bare PID as proof.
type Signaler interface {
	Signal(context.Context, Identity, bool) error
}

// CleanupResult is deliberately limited to observed identities. Estimated is
// true for sampled process trees, which cannot prove an unobserved detached
// descendant never existed. Unknown prevents a caller claiming full cleanup.
type CleanupResult struct {
	KnownGone        bool
	Unknown          bool
	Estimated        bool
	SignalsAttempted int
	SignalsDelivered int
	Remaining        []Identity
	Errors           []string
}

// StopKnown asks each attested process to stop, then escalates surviving
// identities once. The caller must have created and attested the tree; this
// function is not an API for killing an arbitrary model-supplied PID.
func StopKnown(ctx context.Context, tree *Tree, sampler Sampler, signaler Signaler, grace time.Duration) CleanupResult {
	return stopKnown(ctx, tree, sampler, signaler, waitGrace, grace)
}

func stopKnown(ctx context.Context, tree *Tree, sampler Sampler, signaler Signaler, wait func(context.Context, time.Duration) error, grace time.Duration) CleanupResult {
	result := CleanupResult{Estimated: true}
	if tree == nil || sampler == nil || signaler == nil || wait == nil {
		result.Unknown = true
		return result
	}
	observe := func() ([]Process, bool) {
		processes, err := sampler.Processes(ctx)
		if err != nil {
			result.Unknown = true
			result.Errors = append(result.Errors, err.Error())
			return nil, false
		}
		owned, err := observeVerified(ctx, sampler, tree, processes)
		if err != nil {
			result.Unknown = true
			result.Errors = append(result.Errors, err.Error())
			return nil, false
		}
		return owned, true
	}
	for _, force := range []bool{false, true} {
		owned, ok := observe()
		if !ok {
			return result
		}
		if len(owned) == 0 {
			result.KnownGone = true
			return result
		}
		// Children normally have larger PIDs, but correctness does not depend on
		// that: every target is independently revalidated by the signaler.
		for i := len(owned) - 1; i >= 0; i-- {
			result.SignalsAttempted++
			if err := signaler.Signal(ctx, owned[i].Identity, force); err != nil {
				result.Errors = append(result.Errors, err.Error())
			} else {
				result.SignalsDelivered++
			}
		}
		if err := wait(ctx, grace); err != nil {
			result.Unknown = true
			result.Errors = append(result.Errors, err.Error())
			return result
		}
	}
	owned, ok := observe()
	if !ok {
		return result
	}
	for _, p := range owned {
		result.Remaining = append(result.Remaining, p.Identity)
	}
	result.KnownGone = len(result.Remaining) == 0
	return result
}

func waitGrace(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
