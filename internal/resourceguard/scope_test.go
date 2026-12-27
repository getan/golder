package resourceguard

import (
	"context"
	"testing"
)

func TestScopeDerivationIsUniqueAndDoesNotGrantAuthority(t *testing.T) {
	parent := NewScope(context.Background(), ScopeMain)
	ctx := WithScope(t.Context(), parent)
	first, second := NewScope(ctx, ScopeSubagent), NewScope(ctx, ScopeSubagent)
	if parent.ID == "" || first.ID == "" || first.ID == second.ID || first.ParentID != parent.ID || second.ParentID != parent.ID {
		t.Fatalf("invalid scope family: parent=%+v first=%+v second=%+v", parent, first, second)
	}
	first.Kind = "changed"
	if got, ok := ScopeFromContext(ctx); !ok || got != parent {
		t.Fatalf("scope context was mutated: %+v, %t", got, ok)
	}
}

func TestScopeRejectsInvalidLabels(t *testing.T) {
	for _, scope := range []Scope{
		{ID: "id", Kind: "unrecognized"},
		{ID: "id\nforged", Kind: ScopeMain},
		{ID: "id", Kind: ScopeSwarm, Attempt: -1},
	} {
		if err := scope.Validate(); err == nil {
			t.Fatalf("invalid scope accepted: %+v", scope)
		}
	}
}
