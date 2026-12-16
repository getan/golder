package hostcompat

import "testing"

func TestOpenIgnoresInheritedWorkspaceDuringTests(t *testing.T) {
	for k, v := range workspacePane() {
		t.Setenv(k, v)
	}
	t.Setenv(EnvHostReport, "")
	if s := OpenSession(Options{}); s != nil {
		t.Fatal("a unit test opened the workspace inherited from its parent")
	}
	if s := OpenSession(Options{Getenv: env(workspacePane())}); s == nil {
		t.Fatal("explicit test workspace was disabled")
	}
}

func TestTurnReportsRetainLatestConversation(t *testing.T) {
	rec := newRecorder()
	s := openSessionFor(t, rec)
	defer s.Close()
	// Drain every report separately: pending-batch coalescing can otherwise
	// hide the loss of the conversation after the first write.
	check := func(state, id string) {
		t.Helper()
		argv := rec.next(t)
		if stateOfArgv(t, argv) != state || sessionOfArgv(argv) != id {
			t.Fatalf("want %s for %q, got %q", state, id, argv)
		}
	}
	s.Start("original", ResumeArgv("original"))
	check("idle", "original")
	s.TurnStart()
	check("working", "original")
	unblock := s.Block(KindApproval, "confirm")
	check("needs_input", "original")
	unblock()
	check("working", "original")
	s.TurnEnd(false)
	check("done", "original")
	s.Conversation("resumed", ResumeArgv("resumed"))
	rec.next(t)
	s.TurnStart()
	check("working", "resumed")
	s.TurnEnd(true)
	check("errored", "resumed")
	s.Start("invalid id", nil)
	check("idle", "")
	s.TurnStart()
	check("working", "")
}
