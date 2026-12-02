package agenttool

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/memory"
)

func TestMemorySearchDefaultsToCurrentScopesAndAll(t *testing.T) {
	store := newMemoryStoreWithCorpus(t)
	root := store.Root()
	other := writeMemFile(t, root, "permission deadlock in another project",
		"projects", "proj2", "notes", "other.md")
	tool := &MemorySearchTool{
		Store: store,
		DefaultScopes: []memory.ScopeRef{
			{Scope: memory.ScopeGlobal},
			{Scope: memory.ScopeProjects, ScopeID: "proj1"},
			{Scope: memory.ScopeSessions, ScopeID: "sess1"},
		},
	}

	text, _ := runMemorySearch(t, tool, map[string]any{"query": "permission"})
	if strings.Contains(text, other) || strings.Contains(text, "other.md") {
		t.Fatalf("default scope leaked another project:\n%s", text)
	}
	if !strings.Contains(text, "rare.md") {
		t.Fatalf("default scope missed current project:\n%s", text)
	}

	text, _ = runMemorySearch(t, tool, map[string]any{"query": "permission", "scope": "all"})
	if !strings.Contains(text, "other.md") {
		t.Fatalf("scope=all did not cross projects:\n%s", text)
	}

	text, _ = runMemorySearch(t, tool, map[string]any{"query": "permission", "scope": "global"})
	if strings.Contains(text, "other.md") || strings.Contains(text, "rare.md") {
		t.Fatalf("scope=global leaked non-global results:\n%s", text)
	}
}

func TestMemorySearchRejectsUnknownScope(t *testing.T) {
	tool := &MemorySearchTool{Store: newMemoryStoreWithCorpus(t)}
	text, _ := runMemorySearch(t, tool, map[string]any{"query": "permission", "scope": "bogus"})
	if !strings.Contains(text, "unknown scope") {
		t.Fatalf("expected unknown-scope error, got:\n%s", text)
	}
}
