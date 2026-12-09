//go:build darwin || linux

package workspace

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestE2EManagerWorkerLifecycle(t *testing.T) {
	bin := golderBinary(t)
	root, err := os.MkdirTemp("/tmp", "gwm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root = canonical(t, root)
	dir := project(t, root)
	env := isolatedEnv(t, root)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Mock task report\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)
	home := filepath.Join(root, "golder")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf("model = \"mock-model\"\nprotocol = \"openai\"\nbase_url = %q\napi_key = \"fixture-key\"\n", model.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopQuietly(bin, dir, env, "managed") })
	managerCLI := func(args ...string) string {
		t.Helper()
		out, errOut, code := runCLI(t, bin, dir, env, append([]string{"manager"}, args...)...)
		if code != 0 {
			t.Fatalf("manager %v (exit %d): %s %s", args, code, out, errOut)
		}
		return out
	}
	var worker manager.Worker
	if err := json.Unmarshal([]byte(managerCLI("create", "--name", "managed", "--project", dir, "--json")), &worker); err != nil {
		t.Fatal(err)
	}
	if worker.PaneID == "" || worker.Status != manager.WorkerReady {
		t.Fatalf("worker was not bound: %+v", worker)
	}
	managerCLI("stop", worker.ID)
	managerCLI("start", worker.ID)
	var snapshot struct{ Workers []manager.Worker }
	if err := json.Unmarshal([]byte(managerCLI("status", "--json")), &snapshot); err != nil {
		t.Fatal(err)
	}
	var restarted manager.Worker
	for _, got := range snapshot.Workers {
		if got.ID == worker.ID {
			restarted = got
		}
	}
	if restarted.PaneID == "" || restarted.WorkerInstance == worker.WorkerInstance {
		t.Fatalf("worker not restarted: %+v", restarted)
	}
	var neighbor manager.Worker
	if err := json.Unmarshal([]byte(managerCLI("create", "--name", "neighbor", "--workspace", "managed", "--project", dir, "--template", "read-only", "--json")), &neighbor); err != nil {
		t.Fatal(err)
	}
	if neighbor.PaneID == restarted.PaneID {
		t.Fatal("second worker reused the first pane")
	}
	var task manager.Task
	if err := json.Unmarshal([]byte(managerCLI("assign", "--worker", worker.ID, "--goal", "Return a short report", "--timeout", "10s", "--json")), &task); err != nil {
		t.Fatal(err)
	}
	if task.Status != manager.TaskReview || len(task.Evidence) != 1 || task.Evidence[0].Summary != "Mock task report" {
		t.Fatalf("unexpected settled task: %+v", task)
	}
	managerCLI("review", "--task", task.ID, "--verdict", "needs_changes", "--comments", "Add a second check")
	managerCLI("advise", "--task", task.ID, "--body", "Keep the check narrowly scoped")
	if err := json.Unmarshal([]byte(managerCLI("reopen", "--timeout", "10s", "--json", task.ID)), &task); err != nil {
		t.Fatal(err)
	}
	if task.Status != manager.TaskReview || task.Attempt != 2 || len(task.ReviewHistory) != 1 || len(task.Advice) != 1 {
		t.Fatalf("review cycle did not survive CLI restart: %+v", task)
	}
	managerCLI("review", "--task", task.ID, "--verdict", "approve")
	managerCLI("destroy", "--instance", restarted.WorkerInstance, worker.ID)
	// Destroying one worker must leave its neighbor's exact pane usable.
	managerCLI("stop", neighbor.ID)
	managerCLI("destroy", "--instance", neighbor.WorkerInstance, neighbor.ID)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(restarted.GWPTokenFile); !os.IsNotExist(err) {
		t.Fatalf("worker token still present: %v", err)
	}
}

func TestE2EManagerCreatesWorkerBesideCaller(t *testing.T) {
	bin := golderBinary(t)
	root := tempRoot(t)
	dir := project(t, root)
	env := isolatedEnv(t, root)
	// Keep the worker's Unix socket short on macOS as well as Linux.
	env = append(env, "XDG_RUNTIME_DIR="+root)
	const session = "shared"
	socket := filepath.Join(root, "s.sock")
	server := startGolder(t, bin, dir, env, "workspace", "new", session, "--headless", "--shell", "--socket", socket)
	server.nextLine(t)
	t.Cleanup(func() { stopQuietly(bin, dir, env, session) })
	client, err := tuiosctl.Dial(t.Context(), tuiosctl.Options{Socket: socket, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	before, err := client.ListWindows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Invoke the manager from a real pane, not a subprocess that merely has
	// the workspace environment set. Put it away from the focused workspace.
	const callerWorkspace = 2
	outFile := filepath.Join(dir, "worker-result.json")
	caller, err := client.NewWindow(t.Context(), tuiosctl.NewWindowParams{
		Name: "manager-caller", Cwd: dir, Workspace: callerWorkspace, KeepOpen: true,
		Command: []string{"/bin/sh", "-c", `"$1" manager create --name helper --project "$2" --template read-only --json >"$3" && printf '\nMANAGER_CREATED_WORKER\n'`, "manager-test", bin, dir, outFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.WaitFor(t.Context(), tuiosctl.WaitParams{
		Condition: "window-output", Window: caller.WindowID, Pattern: "MANAGER_CREATED_WORKER", Timeout: 15 * time.Second,
	}); err != nil {
		capture, _ := client.CapturePane(t.Context(), caller.WindowID, "recent", 20, false)
		t.Fatalf("manager in a workspace pane did not create a worker: %v\n%s", err, capture.Content)
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	var worker manager.Worker
	if err := json.Unmarshal(data, &worker); err != nil {
		t.Fatal(err)
	}
	if worker.Workspace != session || worker.PaneID == "" || worker.PaneID == caller.WindowID {
		t.Fatalf("worker not bound to a new pane in %q: workspace=%q pane=%q", session, worker.Workspace, worker.PaneID)
	}
	after, err := client.ListWindows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.Total != before.Total+2 || !slices.ContainsFunc(after.Windows, func(w tuiosctl.Window) bool {
		return w.WindowID == worker.PaneID && w.Workspace == callerWorkspace && !w.Focused
	}) {
		t.Fatalf("worker did not land beside caller without focus: %+v", after)
	}
	out, stderr, code := runCLI(t, bin, dir, env, "workspace", "list", "--json")
	var catalog struct{ Sessions []struct{ Name string } }
	if code != 0 || json.Unmarshal([]byte(out), &catalog) != nil || len(catalog.Sessions) != 1 || catalog.Sessions[0].Name != session {
		t.Fatalf("expected just the original workspace, got (exit %d) %s %s", code, out, stderr)
	}
}

func TestE2EManagerWorkerCleansTaskPane(t *testing.T) {
	bin := golderBinary(t)
	root, err := os.MkdirTemp("/tmp", "gwp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root = canonical(t, root)
	dir := project(t, root)
	if seatbelt.New(dir) == nil {
		t.Skip("controlled worker panes require the OS sandbox")
	}
	env := append(isolatedEnv(t, root), "PATH="+os.Getenv("PATH"), "GOLDER_PERMISSIONS=auto", "GOLDER_JEV=off", "GOLDER_SANDBOX=auto")
	const session = "managed"
	socket := filepath.Join(root, "s.sock")
	server := startGolder(t, bin, dir, env, "workspace", "new", session, "--headless", "--shell", "--socket", socket)
	server.nextLine(t)
	t.Cleanup(func() { stopQuietly(bin, dir, env, session) })
	client, err := tuiosctl.Dial(t.Context(), tuiosctl.Options{Socket: socket, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	before, err := client.ListWindows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const helperName = "worker-test-helper"
	type outcome struct {
		window tuiosctl.Window
		err    error
	}
	observed := make(chan outcome, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stream := func(delta any, finish string) {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
			fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", chunk, finish)
		}
		text := func(s string) { stream(map[string]string{"content": s}, "stop") }
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "permission reviewer for golder") {
			text(`{"level":"allow","risk":"low","authorization":"high","rationale":"local test helper"}`)
			return
		}
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				list, err := client.ListWindows(r.Context())
				result := outcome{err: err}
				for _, pane := range list.Windows {
					if pane.DisplayName == helperName {
						result.window = pane
					}
				}
				if err == nil && result.window.WindowID == "" {
					result.err = fmt.Errorf("no helper pane; tool returned %s", msg.Content)
				}
				select {
				case observed <- result:
				default:
				}
				for _, input := range req.Messages {
					if input.Role == "user" && input.Content == "Open a helper and wait for cancellation" {
						<-r.Context().Done()
						return
					}
				}
				text("Task complete without an explicit close call")
				return
			}
		}
		if !slices.ContainsFunc(req.Tools, func(tool struct{ Function struct{ Name string } }) bool {
			return tool.Function.Name == "tuios"
		}) {
			text("Worker has no tuios tool")
			return
		}
		stream(map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "call-helper", "type": "function", "function": map[string]string{
				"name": "tuios", "arguments": `{"action":"new","name":"` + helperName + `","argv":["/bin/sh"],"focus":false}`,
			},
		}}}, "tool_calls")
	}))
	t.Cleanup(model.Close)
	home := filepath.Join(root, "golder")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf("model = \"mock-model\"\nprotocol = \"openai\"\nbase_url = %q\napi_key = \"fixture-key\"\n", model.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	managerCLI := func(args ...string) string {
		t.Helper()
		out, stderr, code := runCLI(t, bin, dir, env, append([]string{"manager"}, args...)...)
		if code != 0 {
			t.Fatalf("manager %v (exit %d): %s %s", args, code, out, stderr)
		}
		return out
	}
	var worker manager.Worker
	if err := json.Unmarshal([]byte(managerCLI("create", "--name", "worker", "--workspace", session, "--project", dir, "--template", "read-only", "--json")), &worker); err != nil {
		t.Fatal(err)
	}
	var task manager.Task
	if err := json.Unmarshal([]byte(managerCLI("assign", "--worker", worker.ID, "--goal", "Open a local shell helper and return a report", "--timeout", "15s", "--json")), &task); err != nil {
		t.Fatal(err)
	}
	if task.Status != manager.TaskReview {
		t.Fatalf("task did not settle after cleanup: %s: %s", task.Status, task.BlockedReason)
	}
	select {
	case got := <-observed:
		if got.err != nil || got.window.Focused {
			t.Fatalf("did not observe an unfocused helper pane: %+v: %v", got.window, got.err)
		}
	default:
		t.Fatalf("model never observed a tool result: %+v", task.Evidence)
	}
	after, err := client.ListWindows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.Total != before.Total+1 || !slices.ContainsFunc(after.Windows, func(w tuiosctl.Window) bool {
		return w.WindowID == worker.PaneID
	}) {
		t.Fatalf("task cleanup did not keep just the original panes and worker: %+v", after)
	}
	managerCLI("review", "--task", task.ID, "--verdict", "approve")
	managerCLI("assign", "--worker", worker.ID, "--goal", "Open a helper and wait for cancellation", "--wait=false")
	select {
	case got := <-observed:
		if got.err != nil || got.window.Focused {
			t.Fatalf("did not observe the second helper: %+v: %v", got.window, got.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no helper to cancel")
	}
	managerCLI("stop", worker.ID)
	after, err = client.ListWindows(t.Context())
	if err != nil || after.Total != before.Total {
		t.Fatalf("worker stop did not clean up the helper before closing the worker: %+v: %v", after, err)
	}
}
