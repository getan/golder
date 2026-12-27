package resourceguard

import (
	"context"
	"fmt"
)

// VerifyDirectChild checks kernel-derived process identities and ancestry at
// attachment time. It is not a tool for adopting an arbitrary model-supplied
// PID: owner must itself be bound to the authenticated launching connection.
func VerifyDirectChild(ctx context.Context, sampler Sampler, owner, child Identity, ownGroup bool) (Process, error) {
	if sampler == nil || owner.PID <= 1 || owner.Start == 0 || child.PID <= 1 || child.Start == 0 || owner.PID == child.PID {
		return Process{}, fmt.Errorf("resourceguard: invalid owner or child identity")
	}
	parent, parentExists, err := sampler.Lookup(ctx, owner.PID)
	if err != nil || !parentExists || parent.Identity != owner {
		return Process{}, fmt.Errorf("resourceguard: launching process identity unavailable")
	}
	proc, childExists, err := sampler.Lookup(ctx, child.PID)
	if err != nil || !childExists || proc.Identity != child || proc.Parent != owner.PID || proc.Start < owner.Start {
		return Process{}, fmt.Errorf("resourceguard: child identity or ancestry unavailable")
	}
	if ownGroup && proc.Group != proc.PID {
		return Process{}, fmt.Errorf("resourceguard: child does not own its process group")
	}
	// Parentage is sampled, not an OS process handle; callers must retain an
	// independently verified runtime binding and revalidate before signaling.
	return proc, nil
}
