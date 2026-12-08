package managerworker

import (
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/manager"
)

func TestApplyTaskPathGrantsRebuildsWorkerPolicy(t *testing.T) {
	previous := grants.Process()
	t.Cleanup(func() { grants.SetProcess(previous) })
	base, err := grants.New(grants.Options{Path: filepath.Join(t.TempDir(), "grants.json")})
	if err != nil {
		t.Fatal(err)
	}
	basePath := t.TempDir()
	if _, err := base.Add(grants.Grant{Path: basePath, Allow: grants.Read, Lifetime: grants.Session}); err != nil {
		t.Fatal(err)
	}
	grants.SetProcess(base)
	w := &worker{baseGrants: base.Entries()}
	project, repo, external := t.TempDir(), t.TempDir(), t.TempDir()
	task := manager.Task{
		WriteScope: manager.WriteScope{Mode: "write", Repo: repo},
		PathGrants: []manager.PathGrant{
			{Path: project, Allow: "e", Scope: "dir"},
			{Path: external, Allow: "r", Scope: "dir"},
		},
	}
	trustMgr, err := w.applyTaskPathGrants(task)
	if err != nil {
		t.Fatal(err)
	}
	if trustMgr == nil || !trustMgr.IsTrusted(project) {
		t.Fatal("execute grant did not establish task trust")
	}
	if !grants.Allows(external, grants.Read) || !grants.Allows(project, grants.Execute) || !grants.Allows(repo, grants.Write) || !grants.Allows(basePath, grants.Read) {
		t.Fatalf("task grants not installed: %+v", grants.Process().Entries())
	}
	if _, err := w.applyTaskPathGrants(manager.Task{}); err != nil {
		t.Fatal(err)
	}
	if grants.Allows(external, grants.Read) || grants.Allows(project, grants.Execute) || !grants.Allows(basePath, grants.Read) {
		t.Fatalf("task grants leaked into the next task: %+v", grants.Process().Entries())
	}
}
