package resourceguard

import (
	"net"
	"testing"
)

func TestPeerIdentityRejectsUnauthenticatedConnection(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := PeerIdentity(t.Context(), a, &fakeSampler{}); err == nil {
		t.Fatal("an in-memory connection was treated as an authenticated peer")
	}
}
