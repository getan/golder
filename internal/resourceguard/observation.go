package resourceguard

import (
	"context"
	"fmt"
)

// observeVerified supplements an enumeration with individual lookups of
// previously attested identities. Incomplete lists and permission denials must
// not be mistaken for proof that a child exited.
func observeVerified(ctx context.Context, sampler Sampler, tree *Tree, processes []Process) ([]Process, error) {
	seen := make(map[int]bool, len(processes))
	for _, p := range processes {
		if seen[p.PID] {
			return nil, fmt.Errorf("resourceguard: duplicate PID in process snapshot")
		}
		seen[p.PID] = true
	}
	for _, id := range tree.knownIdentities() {
		if seen[id.PID] {
			continue
		}
		p, exists, err := sampler.Lookup(ctx, id.PID)
		if err != nil {
			return nil, fmt.Errorf("resourceguard: cannot verify known process: %w", err)
		}
		if exists {
			if p.PID != id.PID || p.Start == 0 {
				return nil, fmt.Errorf("resourceguard: invalid process lookup")
			}
			processes = append(processes, p)
			seen[p.PID] = true
		}
	}
	return tree.Observe(processes)
}
