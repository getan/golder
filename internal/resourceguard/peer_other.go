//go:build !darwin && !linux

package resourceguard

import (
	"context"
	"errors"
	"net"
)

func PeerIdentity(context.Context, net.Conn, Sampler) (Identity, error) {
	return Identity{}, errors.New("resourceguard: authenticated local peer unsupported")
}
