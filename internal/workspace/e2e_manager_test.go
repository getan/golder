//go:build darwin || linux

package workspace

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/manager"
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
