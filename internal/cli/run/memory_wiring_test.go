package run

// Tests for the persistent-memory loop wiring (#481): OpenMemoryStore's
// enabled/disabled contract, MemoryRootFromTools resolving through the opened
// store, and TodoReminders registering the memory reminder provider alongside
// the todo one.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/memory"
)

// TestOpenMemoryStoreDisabled verifies memory.enabled=false yields (nil, nil):
// a disabled store is not an error, so the caller degrades to file-based
// auto-memory without logging a failure.
func TestOpenMemoryStoreDisabled(t *testing.T) {
	store, err := OpenMemoryStore(false)
	if err != nil {
		t.Fatalf("OpenMemoryStore(false) err = %v, want nil", err)
	}
	if store != nil {
		t.Fatalf("OpenMemoryStore(false) store = %v, want nil", store)
	}
}

// TestMemoryDirHonorsGOLDERHome verifies MemoryDir roots the store at
// $GOLDER_HOME/memory when the override is set.
func TestMemoryDirHonorsGOLDERHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOLDER_HOME", dir)
	if got, want := MemoryDir(), filepath.Join(dir, "memory"); got != want {
		t.Errorf("MemoryDir() = %q, want %q", got, want)
	}
}

// TestMemoryRootFromToolsPresent verifies the root is resolved through the
// memory_search tool's Store.Root() when one is wired into the tool set.
func TestMemoryRootFromToolsPresent(t *testing.T) {
	root := t.TempDir()
	store, err := memory.Open(filepath.Join(root, "index.db"), root, "")
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer store.Close()

	tools := []agentcore.AgentTool{&agenttool.MemorySearchTool{Store: store}}
	if got := MemoryRootFromTools(tools); got != root {
		t.Errorf("MemoryRootFromTools = %q, want %q", got, root)
	}
}

// TestMemoryRootFromToolsAbsent verifies the root is "" when no memory_search
// tool (or a store-less one) is present.
func TestMemoryRootFromToolsAbsent(t *testing.T) {
	if got := MemoryRootFromTools(nil); got != "" {
		t.Errorf("MemoryRootFromTools(nil) = %q, want empty", got)
	}
	tools := []agentcore.AgentTool{&agenttool.MemorySearchTool{Store: nil}}
	if got := MemoryRootFromTools(tools); got != "" {
		t.Errorf("MemoryRootFromTools(store-less) = %q, want empty", got)
	}
}

func TestTodoRemindersRegistersMemoryProvider(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := t.TempDir()
	store, err := memory.Open(filepath.Join(root, "index.db"), root, "")
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer store.Close()

	tools := []agentcore.AgentTool{&agenttool.MemorySearchTool{Store: store}}
	if TodoReminders(tools).SetMemoryRecall(true) {
		t.Fatal("an unbound tool must not enable per-turn memory lookup")
	}
	ConfigureMemoryScopes(tools, root, "session-1")
	input := agentcore.MessageList{agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("Follow the prior release convention")})}
	dir := filepath.Join(root, "projects", memory.ProjectID(root), "notes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "release.md"), []byte("Release convention: always sign the archive."), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TodoReminders(tools).Messages(context.Background(), input); len(got) != 0 {
		t.Fatalf("recall should be off by default: %+v", got)
	}
	if err := config.SetMemoryRecall(true); err != nil {
		t.Fatal(err)
	}
	got := TodoReminders(tools).Messages(context.Background(), input)
	if len(got) != 1 || !strings.Contains(agentcore.ContentToText(got[0].(agentcore.UserMessage).Content), "sign the archive") {
		t.Fatalf("configured recall did not inject a scoped match: %+v", got)
	}

	if reg := TodoReminders(nil); reg != nil {
		t.Errorf("TodoReminders(nil) = %v, want nil", reg)
	}
}

func TestConfigureMemoryScopes(t *testing.T) {
	root := t.TempDir()
	store, err := memory.Open(filepath.Join(root, "index.db"), root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tool := &agenttool.MemorySearchTool{Store: store}
	history := &agenttool.SessionSearchTool{}
	ConfigureMemoryScopes([]agentcore.AgentTool{tool, history}, "/work/project-a", "session-1")
	if history.CurrentSessionID != "session-1" || history.ProjectDir != "/work/project-a" {
		t.Fatalf("history scope = %+v", history)
	}
	if len(tool.DefaultScopes) != 3 {
		t.Fatalf("scopes = %+v, want global/project/session", tool.DefaultScopes)
	}
	if tool.DefaultScopes[1] != (memory.ScopeRef{Scope: memory.ScopeProjects, ScopeID: memory.ProjectID("/work/project-a")}) {
		t.Fatalf("project scope = %+v", tool.DefaultScopes[1])
	}
	if tool.DefaultScopes[2] != (memory.ScopeRef{Scope: memory.ScopeSessions, ScopeID: "session-1"}) {
		t.Fatalf("session scope = %+v", tool.DefaultScopes[2])
	}
}
