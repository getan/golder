package manager

import (
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/permissions"
)

func TestPathPolicyPersistsScopesAndMerges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paths.json")
	policy, err := OpenPathPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	shared := t.TempDir()
	workerPath := t.TempDir()
	if _, err := policy.Grant("", shared, "r", "dir", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Grant("worker-1", workerPath, "rw", "dir", "test"); err != nil {
		t.Fatal(err)
	}
	grant, err := policy.Grant("worker-1", workerPath, "e", "dir", "test")
	if err != nil {
		t.Fatal(err)
	}
	if grant.Allow != "rwe" {
		t.Fatalf("merged grant = %+v", grant)
	}
	reloaded, err := OpenPathPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.List(); len(got) != 2 {
		t.Fatalf("reloaded grants = %+v", got)
	}
	if got := reloaded.Snapshot("worker-1"); len(got) != 2 {
		t.Fatalf("worker snapshot = %+v", got)
	}
	if got := reloaded.Snapshot("worker-2"); len(got) != 1 || got[0].Path != permissions.Canonical(shared) {
		t.Fatalf("other worker snapshot = %+v", got)
	}
	if err := reloaded.Revoke("worker-1", workerPath); err != nil {
		t.Fatal(err)
	}
	reloaded, err = OpenPathPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot("worker-1"); len(got) != 1 || got[0].Path != permissions.Canonical(shared) {
		t.Fatalf("snapshot after revoke = %+v", got)
	}
}

func TestPathPolicyRejectsBroadRoot(t *testing.T) {
	policy, err := OpenPathPolicy(filepath.Join(t.TempDir(), "paths.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Grant("", string(filepath.Separator), "r", "dir", "test"); err == nil {
		t.Fatal("filesystem root grant was accepted")
	}
}
