package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/workerproto"
)

// workerScheduleTool forwards to the conversation owner, never to the worker's
// local scheduler. The authenticated control peer and task identity fence it.
type workerScheduleTool struct {
	worker   *worker
	template agentcore.AgentTool
}

func (t *workerScheduleTool) Name() string { return t.template.Name() }
func (t *workerScheduleTool) Description() string {
	return "Manage this worker's schedules in the current Swarm conversation. Schedules are not persisted; when due, they create a new task for this worker after it becomes available. The new task retains the originating task's read/write mode and does not gain permissions. schedule_create accepts one RFC3339 at time (or date, time, time_zone), or every_seconds >= 300. Use schedule_list to inspect and schedule_delete to cancel."
}
func (t *workerScheduleTool) Schema() json.RawMessage { return t.template.Schema() }
func (t *workerScheduleTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (t *workerScheduleTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	w := t.worker
	w.mu.Lock()
	task, peer, active := w.current, w.ownerPeer, w.running && !w.stopping
	w.mu.Unlock()
	if !active || peer == nil || task.ID == "" || task.Attempt < 1 {
		return agentcore.AgentToolResult{}, errors.New("worker schedule: owner or task is unavailable")
	}
	req := manager.ScheduleRequest{Subscription: manager.Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}, Action: t.Name(), Args: args}
	raw, err := json.Marshal(req)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var result agentcore.AgentToolResult
	if err := peer.Call(ctx, workerproto.ChannelControl, "owner.schedule", raw, &result); err != nil {
		return agentcore.AgentToolResult{}, errors.New("worker schedule: owner request failed; inspect before retrying")
	}
	return result, nil
}
