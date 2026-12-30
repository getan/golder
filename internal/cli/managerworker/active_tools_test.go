package managerworker

import (
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
)

func TestWorkerReportEventTracksParallelTools(t *testing.T) {
	w := newTestWorker()
	task := manager.Task{ID: "t", Attempt: 1, WorkerInstance: "i"}
	w.reportEvent(t.Context(), task, "run", agentcore.ToolExecutionStartEvent{ToolCallID: "read-1", ToolName: "read"})
	w.reportEvent(t.Context(), task, "run", agentcore.ToolExecutionStartEvent{ToolCallID: "grep-2", ToolName: "grep"})
	w.mu.Lock()
	if len(w.progress.ActiveTools) != 2 || w.progress.ActiveTool == "" || w.progress.LastProgressAt.IsZero() {
		w.mu.Unlock()
		t.Fatalf("parallel active tools = %+v", w.progress)
	}
	w.mu.Unlock()

	w.reportEvent(t.Context(), task, "run", agentcore.ToolExecutionEndEvent{ToolCallID: "read-1", ToolName: "read"})
	w.mu.Lock()
	if len(w.progress.ActiveTools) != 1 || w.progress.ActiveTool != "grep" || w.progress.ActiveToolID != "grep-2" {
		w.mu.Unlock()
		t.Fatalf("after read end active tools = %+v", w.progress)
	}
	w.mu.Unlock()

	w.reportEvent(t.Context(), task, "run", agentcore.ToolExecutionEndEvent{ToolCallID: "grep-2", ToolName: "grep"})
	w.mu.Lock()
	if len(w.progress.ActiveTools) != 0 || w.progress.ActiveTool != "" || w.progress.ToolStartedAt != (manager.TaskProgress{}).ToolStartedAt {
		w.mu.Unlock()
		t.Fatalf("after all tools ended = %+v", w.progress)
	}
	w.mu.Unlock()
}
