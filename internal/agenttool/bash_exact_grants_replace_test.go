package agenttool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/permissions"
)

func exactPathListed(paths []string, want string) bool {
	target := permissions.Canonical(want)
	for _, path := range paths {
		if permissions.Canonical(path) == target {
			return true
		}
	}
	return false
}

func TestBashSandboxMergesProcessAndOneCallExactFileGrants(t *testing.T) {
	runner := &stubRunner{}
	tool := &BashTool{Sandbox: runner}
	dir := t.TempDir()
	procRead := filepath.Join(dir, "proc-read.txt")
	procWrite := filepath.Join(dir, "proc-write.txt")
	callRead := filepath.Join(dir, "call-read.txt")
	callWrite := filepath.Join(dir, "call-write.txt")
	missingWrite := filepath.Join(dir, "missing.txt")
	for _, path := range []string{procRead, procWrite, callRead, callWrite} {
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := grants.FromSnapshot(grants.Entries{Session: []grants.Grant{
		{Path: procRead, Allow: grants.Read, Scope: grants.Exact, Lifetime: grants.Session},
		{Path: procWrite, Allow: grants.ReadWrite, Scope: grants.Exact, Lifetime: grants.Session},
		{Path: missingWrite, Allow: grants.Write, Scope: grants.Exact, Lifetime: grants.Session},
	}})
	if err != nil {
		t.Fatal(err)
	}
	grants.SetProcess(store)
	t.Cleanup(func() { grants.SetProcess(nil) })
	ctx := agentcore.WithReadGrant(context.Background(), callRead)
	ctx = agentcore.WithWriteGrant(ctx, callWrite)
	if _, err := runBashCtx(t, ctx, tool, map[string]any{"command": "true"}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, path := range []string{procRead, procWrite, callRead} {
		if !exactPathListed(runner.policy.ReadFiles, path) {
			t.Fatalf("ReadFiles missing %s: %+v", path, runner.policy.ReadFiles)
		}
	}
	for _, path := range []string{procWrite, callWrite} {
		if !exactPathListed(runner.policy.WriteFiles, path) {
			t.Fatalf("WriteFiles missing %s: %+v", path, runner.policy.WriteFiles)
		}
	}
	if exactPathListed(runner.policy.WriteFiles, missingWrite) {
		t.Fatalf("missing exact-write file was passed to sandbox: %+v", runner.policy.WriteFiles)
	}
}
