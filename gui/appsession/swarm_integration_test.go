package appsession

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/manager/workspacebackend"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/session"
)

// Opt in with a built GUI executable to exercise the real workspace daemon,
// authenticated worker bootstrap and owner cleanup without calling a model.
func TestGUISwarmRealWorkerBootstrap(t *testing.T) {
	binary := os.Getenv("GOLDER_TEST_GUI_SWARM_BINARY")
	if binary == "" {
		t.Skip("set GOLDER_TEST_GUI_SWARM_BINARY to a built golder-gui executable")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the diagnostic wrapper uses POSIX shell")
	}
	diagnosticDir := t.TempDir()
	logPath := filepath.Join(diagnosticDir, "worker-stderr.log")
	wrapper := filepath.Join(diagnosticDir, "golder-gui-worker")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec \"$GOLDER_TEST_GUI_SWARM_BINARY\" \"$@\" 2>>\"$GOLDER_TEST_GUI_SWARM_LOG\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOLDER_TEST_GUI_SWARM_LOG", logPath)
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("GOLDER_MAX_SUBAGENTS", "4")
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tool := &agenttool.SwarmTool{}
	c := New(Options{GUI: true, Model: "gpt-4.1", ProviderName: "openai", Cwd: t.TempDir(), Store: store,
		Tools: []agentcore.AgentTool{tool}, Permissions: permissions.New(permissions.Auto),
		NewSwarmBackend: func(version string) manager.Backend {
			b := workspacebackend.NewWorkspaceBackend(version)
			b.Executable = wrapper
			return b
		}})
	if err := c.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetSwarmEnabled(true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	result, err := tool.Execute(ctx, "bootstrap", json.RawMessage(`{"action":"spawn","name":"gui-bootstrap","goal":"inspect","mode":"read"}`), nil)
	if err != nil || result.IsError {
		log, _ := os.ReadFile(logPath)
		t.Fatalf("real GUI worker bootstrap: %+v, %v; worker stderr: %s", result, err, log)
	}
	view, err := c.SwarmView(ctx)
	if err != nil || len(view.Workers) != 1 || view.Workers[0].Name != "gui-bootstrap" {
		t.Fatalf("real GUI worker view: %+v, %v", view, err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("real GUI worker cleanup: %v", err)
	}
}
