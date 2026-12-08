package managerworker

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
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
