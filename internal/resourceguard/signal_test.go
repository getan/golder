package resourceguard

import (
	"context"
	"os"
	"testing"
)

func TestSystemSignalerRejectsSelfAndInvalidIDs(t *testing.T) {
	s := SystemSignaler{}
	for _, id := range []Identity{{PID: 0, Start: 1}, {PID: 1, Start: 1}, {PID: os.Getpid(), Start: 1}, {PID: 123, Start: 0}} {
		if err := s.Signal(context.Background(), id, true); err == nil {
			t.Fatalf("unsafe identity accepted: %+v", id)
		}
	}
}
