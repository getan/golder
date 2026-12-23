package managerworker

import (
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
)

func TestWorkerReportsUsageEvenWithoutAnswerText(t *testing.T) {
	w := newTestWorker()
	task := manager.Task{ID: "t", Attempt: 1, WorkerInstance: "i"}
	w.reportEvent(t.Context(), task, "run", agentcore.MessageEndEvent{Message: agentcore.AssistantMessage{
		Usage: &agentcore.Usage{InputTokens: 100, OutputTokens: 12, CacheReadTokens: 40},
	}})
	w.reportEvent(t.Context(), task, "run", agentcore.MessageEndEvent{Message: agentcore.AssistantMessage{}})
	w.reportEvent(t.Context(), task, "run", agentcore.ContextUsageEvent{Tokens: 500, Window: 4096})
	u := w.progress.Usage
	if u.InputTokens != 140 || u.OutputTokens != 12 || u.CacheReadTokens != 40 || u.Responses != 1 || u.MissingResponses != 1 || u.ContextTokens != 500 || u.ContextWindow != 4096 {
		t.Fatalf("worker usage = %+v", u)
	}
}
