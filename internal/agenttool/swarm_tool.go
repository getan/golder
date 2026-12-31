package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
)

func boardPostSteersWorker(text string) bool {
	return manager.BoardMentionSteersWorker(text)
}

// SwarmHandler is installed by an interactive session after the operator opens
// /swarm. The model cannot install or replace its own control plane.
type SwarmHandler interface {
	CallSwarm(context.Context, json.RawMessage) (any, error)
}

type SwarmTool struct {
	mu      sync.RWMutex
	handler SwarmHandler
	mode    *permissions.State
}

func (*SwarmTool) Name() string { return "swarm" }
func (*SwarmTool) Description() string {
	return "Coordinate managed worker processes owned by this session after the operator opens /swarm. " +
		"In Swarm mode use workers for delegated work, including read-only work (mode=read); do not substitute a task subagent. " +
		"Spawn only independent work the user requested, give each worker a clear file scope and a self-contained brief, " +
		"and review its result. Workers share the project tree and retain the normal security gates. " +
		"spawn needs name and goal (or brief), optional mode=read|write and workspaceMode=shared|worktree; assign needs workerId, instance and goal and inherits the worker's effective mode when mode is omitted (coding/write-capable/worktree workers use write, read-only workers use read); an explicit mode must match the worker capability or it is refused before task creation; assign also preflights pane/worker liveness before creating a task and refuses a stale or closed-pane worker; wait needs taskId; " +
		"send and answer need taskId, attempt, instance and message (answer also needs questionId). " +
		"review needs taskId, attempt, instance and verdict; the coordinator inspects evidence and records ordinary task verdicts itself. Involve the user only for permission or security decisions. " +
		"reopen needs taskId, attempt and instance; stop needs workerId and instance; rename needs workerId, instance and name, and assign may also include name to rename a reused worker before dispatch. " +
		"Reusing a worker automatically gives it a fresh unique display name for each new task while its ID and task history stay stable; assign name chooses that fresh name explicitly, and rename can change it without assigning. " +
		"Unused workers are cleaned up automatically: idle workers after the reuse window, then stopped/failed/unreachable records after the retention window; active and scheduled workers are protected and task history stays available. A stale heartbeat is not dispatchable until a probe refreshes it. An unknown worker confirmed process_exited or pane_missing does not occupy a worker slot, while uncertain probes still count conservatively. " +
		"Old failed/blocked tasks whose worker is gone or terminal are dismissed after an hour; reviews remain until an operator decides. " +
		"board_post posts a coordination note (text, optional channel, optional taskId) and may mention @workerName; it defaults to the current task, inherits its big task automatically, and taskId=general posts to Swarm / General. board_read returns posts (since, mentionsOnly, bigTaskId, taskId and group filters optional) with big-task, task, group and goal labels; " +
		"Overview always derives the live Goal, Plan and Threads automatically from authoritative task records; there is no manual plan to maintain and no plan parameter is accepted. " +
		"discard_queued removes one unattempted queued task by taskId, or all orphan queued tasks when taskId is omitted. " +
		"schedule_list lists worker schedules; schedule_delete needs workerId and scheduleId. Schedules are session-local and never grant permissions."
}
func (*SwarmTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"action":{"enum":["spawn","assign","rename","status","wait","send","answer","review","reopen","stop","discard_queued","schedule_list","schedule_delete","board_post","board_read"]},"name":{"type":"string","maxLength":48},"goal":{"type":"string","maxLength":4096},"brief":{"type":"string","maxLength":4096},"mode":{"enum":["read","write"]},"workspaceMode":{"enum":["shared","worktree"]},"taskId":{"type":"string"},"bigTaskId":{"type":"string","maxLength":128},"attempt":{"type":"integer","minimum":1},"workerId":{"type":"string"},"instance":{"type":"string"},"scheduleId":{"type":"string"},"questionId":{"type":"string"},"message":{"type":"string","maxLength":4096},"text":{"type":"string","maxLength":16000},"channel":{"type":"string","maxLength":64},"since":{"type":"integer","minimum":1},"mentionsOnly":{"type":"boolean"},"group":{"type":"string","maxLength":128},"verdict":{"enum":["approve","needs_changes","reject"]},"comments":{"type":"array","items":{"type":"string"},"maxItems":8}},"required":["action"],"additionalProperties":false}`)
}
func (*SwarmTool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }

func (t *SwarmTool) Bind(handler SwarmHandler, mode *permissions.State) {
	t.mu.Lock()
	t.handler, t.mode = handler, mode
	t.mu.Unlock()
}

// Review records the coordinator's verdict on worker evidence; it grants no
// capability and never bypasses permissions or security gates. Only mutations
// that change the session/worker setup follow the live ask permission mode.
func (t *SwarmTool) RequiresOperatorConfirmationFor(raw json.RawMessage) bool {
	var args struct{ Action string }
	if json.Unmarshal(raw, &args) != nil {
		return true
	}
	if args.Action == "review" || args.Action == "schedule_list" || args.Action == "schedule_delete" ||
		args.Action == "board_read" {
		return false
	}
	t.mu.RLock()
	mode := t.mode
	t.mu.RUnlock()
	if args.Action == "board_post" {
		return mode != nil && mode.Mode() == permissions.Ask && boardPostSteersWorker(func() string {
			var detail struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(raw, &detail)
			return detail.Text
		}())
	}
	return mode != nil && mode.Mode() == permissions.Ask && args.Action != "status" && args.Action != "wait"
}

func (t *SwarmTool) Execute(ctx context.Context, id string, raw json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	t.mu.RLock()
	handler, mode := t.handler, t.mode
	t.mu.RUnlock()
	if handler == nil {
		return errorResult("swarm: open /swarm in this session before creating workers"), nil
	}
	var args struct{ Action string }
	if json.Unmarshal(raw, &args) != nil {
		return errorResult("swarm: invalid action"), nil
	}
	if mode != nil && mode.Mode() == permissions.ReadOnly && args.Action != "status" && args.Action != "wait" &&
		args.Action != "schedule_list" && args.Action != "schedule_delete" && args.Action != "board_read" {
		return errorResult("swarm: this action is unavailable in read-only mode"), nil
	}
	if t.RequiresOperatorConfirmationFor(raw) && !agentcore.OperatorConfirmedFor(ctx, id, t.Name(), raw) {
		return agentcore.AgentToolResult{}, errors.New("swarm: exact operator confirmation is required")
	}
	value, err := handler.CallSwarm(ctx, raw)
	if err != nil {
		return errorResult("swarm: " + err.Error()), nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return errorResult("swarm: could not render result"), nil
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(string(data))}}, nil
}
