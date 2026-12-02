package memory

import "testing"

func TestProjectIDStableAndDistinct(t *testing.T) {
	first := ProjectID("/work/project-a")
	if first == "" {
		t.Fatal("ProjectID returned an empty id")
	}
	if again := ProjectID("/work/project-a/."); again != first {
		t.Fatalf("ProjectID not stable: %q != %q", first, again)
	}
	if other := ProjectID("/work/project-b"); other == first {
		t.Fatalf("different projects shared id %q", first)
	}
}

func TestDefaultScopes(t *testing.T) {
	scopes := DefaultScopes("proj", "sess")
	if len(scopes) != 3 {
		t.Fatalf("scopes = %+v, want global/project/session", scopes)
	}
	if scopes[0] != (ScopeRef{Scope: ScopeGlobal}) {
		t.Fatalf("first scope = %+v, want global", scopes[0])
	}
	if scopes[1] != (ScopeRef{Scope: ScopeProjects, ScopeID: "proj"}) {
		t.Fatalf("project scope = %+v", scopes[1])
	}
	if scopes[2] != (ScopeRef{Scope: ScopeSessions, ScopeID: "sess"}) {
		t.Fatalf("session scope = %+v", scopes[2])
	}
	if got := DefaultScopes("", ""); len(got) != 1 || got[0].Scope != ScopeGlobal {
		t.Fatalf("empty ids should leave only global: %+v", got)
	}
}
