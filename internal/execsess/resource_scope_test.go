package execsess

import (
	"context"
	"testing"

	"github.com/getan/golder/internal/resourceguard"
)

func TestSessionRetainsResourceScopeAcrossSnapshots(t *testing.T) {
	scope := resourceguard.NewScope(context.Background(), resourceguard.ScopeSubagent)
	s := newSession("test", StartRequest{Scope: scope})
	if got := s.Snapshot().Scope; got != scope {
		t.Fatalf("scope = %+v, want %+v", got, scope)
	}
}
