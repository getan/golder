package resourceguard

import (
	"bytes"
	"testing"
)

func TestGuardianProofBindsChallengeAndBothPeers(t *testing.T) {
	client := Identity{PID: 10, Start: 100}
	server := Identity{PID: 20, Start: 200}
	base := guardianProof("test-token", []byte("challenge"), client, server)
	for _, altered := range [][]byte{
		guardianProof("different-token", []byte("challenge"), client, server),
		guardianProof("test-token", []byte("different"), client, server),
		guardianProof("test-token", []byte("challenge"), Identity{PID: 10, Start: 101}, server),
		guardianProof("test-token", []byte("challenge"), client, Identity{PID: 21, Start: 200}),
	} {
		if bytes.Equal(base, altered) {
			t.Fatal("guardian proof did not bind its inputs")
		}
	}
}
