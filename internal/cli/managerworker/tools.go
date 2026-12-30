package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/workerproto"
)

type managerAskTool struct{ worker *worker }

func (*managerAskTool) Name() string { return "manager_ask" }
func (*managerAskTool) Description() string {
	return "Ask the manager a question. Use blocking=true only when the answer is required before continuing."
}
func (*managerAskTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"body":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},"blocking":{"type":"boolean"},"urgency":{"type":"string"},"context":{"type":"string"}},"required":["body"],"additionalProperties":false}`)
}
func (*managerAskTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (t *managerAskTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var req struct {
		Body     string   `json:"body"`
		Options  []string `json:"options"`
		Blocking bool     `json:"blocking"`
		Urgency  string   `json:"urgency"`
		Context  string   `json:"context"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	task := t.worker.currentTask()
	if task.ID == "" {
		return agentcore.AgentToolResult{}, errors.New("manager_ask: no active task")
	}
	id := fmt.Sprintf("q-worker-%d-%d", task.Attempt, t.worker.questionID.Add(1))
	expires := time.Now().Add(15 * time.Minute)
	if req.Blocking {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, expires)
		defer cancel()
	}
	for i := range req.Options {
		req.Options[i] = workerText(req.Options[i], 120)
	}
	payload, _ := json.Marshal(manager.QuestionRequest{
		ID: id, TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
		Body: workerText(req.Body, 1000), Options: req.Options[:min(8, len(req.Options))], Blocking: req.Blocking, Urgency: workerText(req.Urgency, 24), Context: workerText(req.Context, 500), ExpiresAt: expires,
	})
	var waiting chan manager.Question
	if req.Blocking {
		waiting = make(chan manager.Question, 1)
		t.worker.mu.Lock()
		t.worker.pending[id] = waiting
		t.worker.mu.Unlock()
		defer func() {
			t.worker.mu.Lock()
			delete(t.worker.pending, id)
			t.worker.mu.Unlock()
		}()
	}
	if err := t.worker.notify(ctx, workerproto.ChannelQA, "worker.question", payload); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if !req.Blocking {
		return textResult("Question sent to manager."), nil
	}
	select {
	case answer := <-waiting:
		if answer.Status == "rejected" {
			return textResult("Manager rejected the question."), nil
		}
		return textResult(answer.Answer), nil
	case <-ctx.Done():
		return agentcore.AgentToolResult{}, ctx.Err()
	}
}

type managerExplainTool struct{ worker *worker }

func (*managerExplainTool) Name() string { return "manager_explain" }
func (*managerExplainTool) Description() string {
	return "Send a concise progress explanation to the manager without asking for a decision."
}
func (*managerExplainTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"body":{"type":"string"}},"required":["body"],"additionalProperties":false}`)
}
func (*managerExplainTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *managerExplainTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var req struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	task := t.worker.currentTask()
	if task.ID == "" {
		return agentcore.AgentToolResult{}, errors.New("manager_explain: no active task")
	}
	payload, _ := json.Marshal(struct {
		TaskID         string `json:"taskId"`
		Attempt        int    `json:"attempt"`
		WorkerInstance string `json:"workerInstance"`
		Body           string `json:"body"`
	}{task.ID, task.Attempt, task.WorkerInstance, workerText(req.Body, 1000)})
	if err := t.worker.notify(ctx, workerproto.ChannelEvents, "worker.explanation", payload); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	return textResult("Explanation sent to manager."), nil
}

type boardPostTool struct{ worker *worker }

func (*boardPostTool) Name() string { return "board_post" }
func (*boardPostTool) Description() string {
	return "Post a short coordination note to the shared swarm board. Mention @workerName only for a teammate who must act next; @coordinator reports to the coordinator. Board posts do not change task state or grant permissions."
}
func (*boardPostTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string","maxLength":4000},"channel":{"type":"string","maxLength":64}},"required":["text"],"additionalProperties":false}`)
}
func (*boardPostTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *boardPostTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var req struct {
		Text    string `json:"text"`
		Channel string `json:"channel"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	task := t.worker.currentTask()
	if task.ID == "" {
		return agentcore.AgentToolResult{}, errors.New("board_post: no active task")
	}
	if strings.TrimSpace(req.Text) == "" {
		return agentcore.AgentToolResult{}, errors.New("board_post: text is required")
	}
	text := workerText(req.Text, 4000)
	if t.worker.env.Permissions != nil &&
		t.worker.env.Permissions.Mode() == permissions.Ask && manager.BoardMentionSteersWorker(text) {
		return agentcore.AgentToolResult{}, errors.New("board_post: mentioning a worker requires operator confirmation; report this blocker instead of seeking a bypass")
	}
	payload, _ := json.Marshal(manager.BoardWorkerRequest{
		TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
		Text: text, Channel: workerText(req.Channel, 64),
	})
	if err := t.worker.notify(ctx, workerproto.ChannelEvents, "worker.board", payload); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	return textResult("Board post queued."), nil
}

type managerAnswerTool struct{ worker *worker }

func (*managerAnswerTool) Name() string { return "manager_answer" }
func (*managerAnswerTool) Description() string {
	return "Answer an open question from the manager."
}
func (*managerAnswerTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"questionId":{"type":"string"},"answer":{"type":"string"},"reject":{"type":"boolean"}},"required":["questionId","answer"],"additionalProperties":false}`)
}
func (*managerAnswerTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *managerAnswerTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var req struct {
		QuestionID string `json:"questionId"`
		Answer     string `json:"answer"`
		Reject     bool   `json:"reject"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	task := t.worker.currentTask()
	if task.ID == "" {
		return agentcore.AgentToolResult{}, errors.New("manager_answer: no active task")
	}
	payload, _ := json.Marshal(manager.AnswerRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, QuestionID: req.QuestionID, Answer: workerText(req.Answer, 1000), Reject: req.Reject})
	if err := t.worker.notify(ctx, workerproto.ChannelEvents, "worker.answer", payload); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	return textResult("Answer sent to manager."), nil
}

func textResult(text string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func workerText(text string, limit int) string {
	if text == "" {
		return ""
	}
	if r := redact.Default(); r != nil {
		return manager.Brief(r.Text(redact.SeamShare, "", text), limit)
	}
	return "[worker text withheld: redaction disabled]"
}

func workerOutput(text string, limit int) string {
	if text == "" {
		return ""
	}
	if r := redact.Default(); r != nil {
		return manager.BriefMultiline(r.Text(redact.SeamShare, "", text), limit)
	}
	return "[worker text withheld: redaction disabled]"
}

type taskReportTool struct {
	worker *worker
	name   string
}

func (t taskReportTool) Name() string { return t.name }
func (t taskReportTool) Description() string {
	switch t.name {
	case "task_submit_review":
		return "Submit a short redacted summary and finish the task run for manager review."
	case "task_evidence":
		return "Report explicitly observed evidence. Never claim tests you did not run."
	default:
		return "Set the current task progress step."
	}
}
func (t taskReportTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"body":{"type":"string","maxLength":4000}},"required":["body"],"additionalProperties":false}`)
}
func (t taskReportTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (t taskReportTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var req struct{ Body string }
	if err := json.Unmarshal(args, &req); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	task := t.worker.currentTask()
	if task.ID == "" {
		return agentcore.AgentToolResult{}, errors.New("no active manager task")
	}
	if t.name == "task_progress" {
		data, _ := json.Marshal(manager.ProgressRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Progress: manager.TaskProgress{Step: workerText(req.Body, 120)}})
		return textResult("Progress recorded."), t.worker.notify(ctx, workerproto.ChannelEvents, "task.progress", data)
	}
	if redact.Default() == nil {
		return agentcore.AgentToolResult{}, errors.New("cannot share evidence when redaction is disabled")
	}
	data, _ := json.Marshal(manager.EvidenceRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Evidence: manager.Evidence{Kind: "summary", Source: t.name, Redacted: true, Summary: workerText(req.Body, 3500)}})
	if err := t.worker.notify(ctx, workerproto.ChannelEvidence, "task.evidence", data); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	result := textResult("Evidence recorded.")
	if t.name == "task_submit_review" {
		t.worker.submitReview.Store(true)
		finished := true
		result.Terminate = &finished
	}
	return result, nil
}
