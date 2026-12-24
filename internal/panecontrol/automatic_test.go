package panecontrol

import (
	"os"
	"testing"
	"time"
)

func TestAutomaticCleanupRefusesClaimedOrUnreadablePaneState(t *testing.T) {
	s := testStore(t)
	agent := testAgent("operator", "operator's agent")
	if err := s.Register(agent); err != nil {
		t.Fatal(err)
	}
	_, err := s.Claim(ClaimRequest{Lease: Lease{SessionID: "work", WindowID: "worker", Workspace: 1,
		AgentID: agent.ID, ConversationID: agent.ConversationID, Scope: ScopeSession, DaemonID: "daemon"}})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	if err := s.WithUnclaimed("work", "worker", func() error { called = true; return nil }); err == nil || called {
		t.Fatalf("claimed pane cleanup ran: called=%t err=%v", called, err)
	}
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := s.WithUnclaimed("work", "worker", func() error { called = true; return nil }); err == nil || called {
		t.Fatalf("stale claim was treated as permission to close: called=%t err=%v", called, err)
	}
	if err := s.WithUnclaimed("work", "different", func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("unclaimed pane cleanup: called=%t err=%v", called, err)
	}
	if err := os.WriteFile(s.Path(), []byte("invalid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	called = false
	if err := s.WithUnclaimed("work", "worker", func() error { called = true; return nil }); err == nil || called {
		t.Fatalf("cleanup ran despite unknown claim state: called=%t err=%v", called, err)
	}
}
