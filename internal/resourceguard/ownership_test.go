package resourceguard

import "testing"

func TestVerifyDirectChildRejectsSpoofedAndReusedProcesses(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 10}, Parent: 2, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 11}, Parent: 100, Group: 101}
	s := &fakeSampler{processes: []Process{owner, child}}
	if got, err := VerifyDirectChild(t.Context(), s, owner.Identity, child.Identity, true); err != nil || got != child {
		t.Fatalf("valid child=%+v err=%v", got, err)
	}
	for _, tt := range []struct {
		name  string
		owner Identity
		child Identity
	}{
		{"reused owner", Identity{PID: 100, Start: 99}, child.Identity},
		{"reused child", owner.Identity, Identity{PID: 101, Start: 99}},
		{"different process", owner.Identity, Identity{PID: 102, Start: 12}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := VerifyDirectChild(t.Context(), s, tt.owner, tt.child, true); err == nil {
				t.Fatal("unverified process was accepted")
			}
		})
	}
	s.mu.Lock()
	s.processes[1].Parent = 1
	s.mu.Unlock()
	if _, err := VerifyDirectChild(t.Context(), s, owner.Identity, child.Identity, true); err == nil {
		t.Fatal("an orphan was accepted as a newly launched child")
	}
}

func TestVerifyDirectChildRequiresItsOwnGroupWhenRequested(t *testing.T) {
	owner := Process{Identity: Identity{PID: 100, Start: 10}, Parent: 2, Group: 100}
	child := Process{Identity: Identity{PID: 101, Start: 11}, Parent: 100, Group: 100}
	s := &fakeSampler{processes: []Process{owner, child}}
	if _, err := VerifyDirectChild(t.Context(), s, owner.Identity, child.Identity, true); err == nil {
		t.Fatal("a shared process group was accepted")
	}
	if _, err := VerifyDirectChild(t.Context(), s, owner.Identity, child.Identity, false); err != nil {
		t.Fatalf("independently supervised child: %v", err)
	}
}
