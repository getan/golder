package managerworker

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/workerproto"
)

func TestWorkerJournalRetainsReviewAcrossGap(t *testing.T) {
	w := newTestWorker()
	w.current = manager.Task{ID: "task-1", Attempt: 2, WorkerInstance: "worker-1"}
	sub := manager.Subscription{TaskID: w.current.ID, Attempt: w.current.Attempt, WorkerInstance: w.current.WorkerInstance}
	identity, _ := json.Marshal(sub)
	if err := w.notify(t.Context(), workerproto.ChannelEvents, "worker.explanation", identity); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= manager.ReplayLimit+1; i++ {
		data, _ := json.Marshal(manager.ProgressRequest{TaskID: sub.TaskID, Attempt: sub.Attempt, WorkerInstance: sub.WorkerInstance, Progress: manager.TaskProgress{Tokens: i}})
		if err := w.notify(t.Context(), workerproto.ChannelEvents, "task.progress", data); err != nil {
			t.Fatal(err)
		}
	}
	w.finishTask(t.Context(), w.current)
	raw, err := w.subscribe(identity)
	if err != nil {
		t.Fatal(err)
	}
	var batch manager.WorkerReplay
	if err := json.Unmarshal(raw, &batch); err != nil {
		t.Fatal(err)
	}
	if !batch.Gap || batch.Progress.Tokens != manager.ReplayLimit+1 || len(batch.Events) != 2 || batch.Events[1].Method != "task.review" {
		t.Fatalf("replay: %+v", batch)
	}
}

func TestWorkerPatchScopeRejectsReadAndOutsideWrites(t *testing.T) {
	project := t.TempDir()
	scope := manager.WriteScope{Mode: "write", Repo: project, LeaseID: "fixture", LeaseExpiresAt: time.Now().Add(time.Minute)}
	call := func(path string) agentcore.AgentToolCall {
		data, _ := json.Marshal(map[string]string{"patch": "*** Begin Patch\n*** Add File: " + path + "\n+ok\n*** End Patch"})
		return agentcore.AgentToolCall{Name: "apply_patch", Arguments: data}
	}
	if dec := scopeGate(scope, project, nil)(t.Context(), call("in.txt")); dec != nil {
		t.Fatalf("in-scope patch: %+v", dec)
	}
	if dec := scopeGate(scope, project, nil)(t.Context(), call(filepath.Join(t.TempDir(), "outside.txt"))); dec == nil || !dec.Block {
		t.Fatal("outside patch allowed")
	}
	if dec := scopeGate(manager.WriteScope{Mode: "read"}, project, nil)(t.Context(), call("in.txt")); dec == nil || !dec.Block {
		t.Fatal("read task could patch")
	}
}

func TestWorkerPatchScopeEnforcesManagerPathGrants(t *testing.T) {
	previous := grants.Process()
	t.Cleanup(func() { grants.SetProcess(previous) })
	store, err := grants.New(grants.Options{Path: filepath.Join(t.TempDir(), "grants.json")})
	if err != nil {
		t.Fatal(err)
	}
	grants.SetProcess(store)
	project := t.TempDir()
	scope := manager.WriteScope{Mode: "write", Repo: project, LeaseID: "fixture", LeaseExpiresAt: time.Now().Add(time.Minute)}
	task := manager.Task{WriteScope: scope, PathGrants: []manager.PathGrant{{Path: project, Allow: "e", Scope: "dir"}}}
	call := agentcore.AgentToolCall{Name: "apply_patch", Arguments: json.RawMessage(`{"patch":"*** Begin Patch\n*** Add File: in.txt\n+ok\n*** End Patch"}`)}
	if decision := scopeGateForTask(task, project, nil)(t.Context(), call); decision == nil || !decision.Block {
		t.Fatal("write without a manager write grant was allowed")
	}
	if _, err := store.Add(grants.Grant{Path: project, Allow: grants.Full, Lifetime: grants.Session}); err != nil {
		t.Fatal(err)
	}
	if decision := scopeGateForTask(task, project, nil)(t.Context(), call); decision != nil {
		t.Fatalf("granted write was blocked: %+v", decision)
	}
	if _, err := store.Remove(project); err != nil {
		t.Fatal(err)
	}
	if decision := scopeGateForTask(task, project, nil)(t.Context(), call); decision == nil || !decision.Block {
		t.Fatal("write without execute/trust was allowed")
	}
}

func TestWorkerReadScopeStaysInsideProject(t *testing.T) {
	project := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	gate := scopeGateForTask(manager.Task{}, project, nil)
	if decision := gate(t.Context(), agentcore.AgentToolCall{Name: "read", Arguments: json.RawMessage(`{"path":"README.md"}`)}); decision != nil {
		t.Fatalf("in-project read was blocked: %+v", decision)
	}
	if decision := gate(t.Context(), agentcore.AgentToolCall{Name: "read", Arguments: json.RawMessage(`{"path":"../secret.txt"}`)}); decision == nil || !decision.Block {
		t.Fatal("out-of-project read was allowed")
	}
	if decision := gate(t.Context(), agentcore.AgentToolCall{Name: "grep", Arguments: json.RawMessage(`{"pattern":"x","path":["src","../outside"]}`)}); decision == nil || !decision.Block {
		t.Fatal("mixed in/out-of-project search was allowed")
	}
	if decision := gate(t.Context(), agentcore.AgentToolCall{Name: "find", Arguments: json.RawMessage(`{"glob":"*"}`)}); decision != nil {
		t.Fatalf("default project search was blocked: %+v", decision)
	}
	_ = outside
}
