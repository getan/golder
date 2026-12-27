//go:build darwin || linux

package resourceguard

import (
	"context"
	"fmt"
	"net"
)

// PeerIdentity binds an accepted local connection to the kernel-reported peer;
// JSON fields or client-supplied process IDs never provide this authority.
func PeerIdentity(ctx context.Context, conn net.Conn, sampler Sampler) (Identity, error) {
	peer, ok := conn.(*net.UnixConn)
	if !ok || sampler == nil {
		return Identity{}, fmt.Errorf("resourceguard: authenticated local peer unavailable")
	}
	pid, err := socketPeerPID(peer)
	if err != nil || pid <= 1 {
		return Identity{}, fmt.Errorf("resourceguard: authenticated peer PID unavailable")
	}
	p, exists, err := sampler.Lookup(ctx, pid)
	if err != nil || !exists || p.PID != pid || p.Start == 0 {
		return Identity{}, fmt.Errorf("resourceguard: authenticated peer identity unavailable")
	}
	return p.Identity, nil
}
