package managercmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
)

func TestManagerProjectDefaults(t *testing.T) {
	root := permissions.Canonical(t.TempDir())
	nested := filepath.Join(root, "src")
	for _, dir := range []string{nested, filepath.Join(root, ".git")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := managerProject(nested, ""); err != nil || got != root {
		t.Fatalf("project = %q, %v; want %q", got, err, root)
	}
	if got, err := managerProject(root, "src"); err != nil || got != nested {
		t.Fatalf("explicit project = %q, %v; want %q", got, err, nested)
	}
	if _, err := managerProject(root, "https://example.com/repo"); err == nil {
		t.Fatal("accepted a repository URL")
	}
	t.Setenv("GOLDER_HOME", filepath.Join(root, "private-state"))
	if _, err := managerProject(nested, ""); err == nil {
		t.Fatal("accepted a project containing private state")
	}
}

type captureWorkerBackend struct {
	manager.Backend
	request manager.CreateWorkerRequest
}

func (b *captureWorkerBackend) DefaultWorkerWorkspace(string) string { return "shared" }

func (b *captureWorkerBackend) CreateWorker(_ context.Context, req manager.CreateWorkerRequest) (manager.Worker, error) {
	b.request = req
	return manager.Worker{ID: "reviewer", Project: req.Project, Template: req.Template, Capabilities: []string{"read"},
		WorkerInstance: "one", GWPSocket: "test-socket", GWPTokenFile: "test-token-file"}, nil
}

func TestManagerToolDefaultsBeforeApproval(t *testing.T) {
	backend := &captureWorkerBackend{}
	m, err := manager.NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	project := permissions.Canonical(t.TempDir())
	tools := managerTools(m, project, true, permissions.New(permissions.Ask))
	for _, tc := range []struct {
		name, args string
		want       map[string]string
	}{
		{"workers_create", `{"name":"reviewer"}`, map[string]string{"name": "reviewer", "project": project, "template": "read-only", "workspace": "shared"}},
		{"tasks_create", `{"goal":"Review the docs"}`, map[string]string{"goal": "Review the docs", "mode": "read"}},
		{"tasks_create", `{"goal":"Edit the docs","mode":"write"}`, map[string]string{"goal": "Edit the docs", "mode": "write", "repo": project}},
	} {
		var reviewed map[string]string
		cfg := agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{
			Registry: run.ToolRegistry(tools),
			BeforeToolCall: func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
				if !call.RequireOperatorConfirmation {
					t.Fatal("preparation removed the approval requirement")
				}
				if err := json.Unmarshal(call.Arguments, &reviewed); err != nil {
					t.Fatal(err)
				}
				return &agentcore.BeforeToolCallDecision{OperatorConfirmed: true}
			},
		}}
		res, _ := agenttool.ExecuteToolCalls(t.Context(), cfg, []agentcore.AgentToolCall{{ID: "test", Name: tc.name, Arguments: json.RawMessage(tc.args)}}, nil)
		if res[0].IsError {
			t.Fatalf("%s: %s", tc.name, agentcore.ContentToText(res[0].Content))
		}
		if len(reviewed) != len(tc.want) {
			t.Fatalf("%s prepared %v; want %v", tc.name, reviewed, tc.want)
		}
		for k, want := range tc.want {
			if reviewed[k] != want {
				t.Fatalf("%s prepared %v; want %v", tc.name, reviewed, tc.want)
			}
		}
	}
	if got := backend.request; got.Project != project || got.Template != "read-only" || got.Workspace != "shared" {
		t.Fatalf("worker backend received %+v", got)
	}
	if tasks := m.Tasks(); len(tasks) != 2 || !slices.ContainsFunc(tasks, func(task manager.Task) bool {
		return task.WriteScope.Mode == "write" && task.WriteScope.Repo == project
	}) {
		t.Fatalf("task defaults not persisted: %+v", tasks)
	}
}

func TestManagerCanReadAndPatchWithoutAWorker(t *testing.T) {
	// Exercise the in-process fallback on a synthetic project.
	t.Setenv("GOLDER_SANDBOX", "off")
	m, err := manager.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	project, outside := permissions.Canonical(t.TempDir()), t.TempDir()
	tools := projectTools(m, project, nil)
	reg := run.ToolRegistry(tools)
	for _, name := range []string{"read", "grep", "find", "view_image", "apply_patch", "todo", "get_context_remaining", "new_context", "bash", "write_stdin", "webfetch", "websearch"} {
		if _, ok := reg.Get(name); !ok {
			t.Fatalf("missing %q", name)
		}
	}
	bash, _ := reg.Get("bash")
	// The manager does first-line work itself (git, tests, builds), so its shell
	// is writable; the lease now serializes dispatch instead. See
	// run.ManagedSessionTools and manager.AssignTask.
	if bash.(*agenttool.BashTool).InspectOnly {
		t.Fatal("manager shell is read-only, so first-line work is impossible")
	}
	edit, _ := reg.Get("apply_patch")
	args, _ := json.Marshal(map[string]string{"patch": "*** Begin Patch\n*** Add File: notes.txt\n+local edit\n*** End Patch"})
	if _, err := edit.Execute(t.Context(), "edit", args, nil); err == nil {
		t.Fatal("unapproved patch succeeded")
	}
	ctx := agentcore.WithOperatorConfirmation(t.Context(), "edit", edit.Name(), args)
	if result, err := edit.Execute(ctx, "edit", args, nil); err != nil || result.IsError {
		t.Fatalf("confirmed patch failed: %+v, %v", result, err)
	}
	read, _ := reg.Get("read")
	if result, err := read.Execute(t.Context(), "read", json.RawMessage(`{"path":"notes.txt"}`), nil); err != nil || result.IsError || !strings.Contains(agentcore.ContentToText(result.Content), "local edit") {
		t.Fatalf("read after patch failed: %+v, %v", result, err)
	}
	if err := os.Symlink(outside, filepath.Join(project, "external")); err == nil {
		if _, err := read.Execute(agentcore.WithReadGrant(t.Context(), outside), "read", json.RawMessage(`{"path":"external/notes.txt"}`), nil); err == nil {
			t.Fatal("external symlink accepted with a read grant")
		}
	}
	if len(m.Workers()) != 0 || len(m.Tasks()) != 0 || len(m.Leases()) != 0 {
		t.Fatal("direct work left a worker, task or lease behind")
	}
}
