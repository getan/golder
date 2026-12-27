package resourceguard

import "testing"

func TestTreeRetainsObservedOrphanAndRejectsPIDReuse(t *testing.T) {
	root := Identity{PID: 100, Start: 10}
	tree, err := NewTree(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	first := []Process{
		{Identity: root, Parent: 5, Group: 100},
		{Identity: Identity{PID: 101, Start: 11}, Parent: 100, Group: 100},
		{Identity: Identity{PID: 102, Start: 12}, Parent: 101, Group: 102},
		{Identity: Identity{PID: 500, Start: 20}, Parent: 1, Group: 500},
	}
	got, err := tree.Observe(first)
	if err != nil || len(got) != 3 || !containsProcess(got, 102, 12) || containsProcess(got, 500, 20) {
		t.Fatalf("unexpected first tree: %+v, %v", got, err)
	}
	// The shell is gone, and a previously observed child has become an orphan.
	second := []Process{
		{Identity: Identity{PID: 101, Start: 11}, Parent: 1, Group: 100},
		{Identity: Identity{PID: 102, Start: 12}, Parent: 1, Group: 102},
		{Identity: Identity{PID: 103, Start: 13}, Parent: 101, Group: 100},
		{Identity: Identity{PID: 500, Start: 20}, Parent: 1, Group: 500},
	}
	got, err = tree.Observe(second)
	if err != nil || len(got) != 3 || !containsProcess(got, 102, 12) || !containsProcess(got, 103, 13) {
		t.Fatalf("lost observed orphan or descendant: %+v, %v", got, err)
	}
	// A reused PID must not inherit the old process's authority.
	third := []Process{
		{Identity: Identity{PID: 101, Start: 99}, Parent: 1, Group: 101},
		{Identity: Identity{PID: 500, Start: 20}, Parent: 1, Group: 500},
	}
	if got, err := tree.Observe(third); err != nil || len(got) != 0 {
		t.Fatalf("reused PID was adopted: %+v, %v", got, err)
	}
}

func TestTreeDoesNotAdoptUnanchoredProcessGroup(t *testing.T) {
	tree, err := NewTree(Identity{PID: 100, Start: 10}, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tree.Observe([]Process{{Identity: Identity{PID: 101, Start: 11}, Parent: 1, Group: 100}})
	if err == nil || len(got) != 0 {
		t.Fatalf("unverified group was adopted: %+v, %v", got, err)
	}
}

func TestTreeFindsNestedProcessesRegardlessOfSnapshotOrder(t *testing.T) {
	root := Identity{PID: 100, Start: 10}
	tree, err := NewTree(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tree.Observe([]Process{
		{Identity: Identity{PID: 102, Start: 12}, Parent: 101, Group: 102},
		{Identity: Identity{PID: 101, Start: 11}, Parent: 100, Group: 100},
		{Identity: root, Parent: 5, Group: 100},
	})
	if err != nil || len(got) != 3 {
		t.Fatalf("lost nested child: %+v, %v", got, err)
	}
}

func TestTreeRejectsInconsistentSnapshotWithoutForgettingIdentity(t *testing.T) {
	root := Identity{PID: 100, Start: 10}
	tree, err := NewTree(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := []Process{{Identity: root, Group: 100}, {Identity: Identity{PID: 100, Start: 99}, Group: 100}}
	if got, err := tree.Observe(duplicate); err == nil || len(got) != 0 {
		t.Fatalf("ambiguous PID was accepted: %+v, %v", got, err)
	}
	if got, err := tree.Observe([]Process{{Identity: root, Group: 100}}); err != nil || len(got) != 1 {
		t.Fatalf("ambiguous sample destroyed the original identity: %+v, %v", got, err)
	}
}

func containsProcess(ps []Process, pid int, start uint64) bool {
	for _, p := range ps {
		if p.PID == pid && p.Start == start {
			return true
		}
	}
	return false
}
