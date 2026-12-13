package managercmd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
)

type controlTool struct {
	name, description, schema string
	confirm                   bool
	mode                      *permissions.State
	do                        func(context.Context, json.RawMessage) (any, error)
}

// A preparer resolves defaults before the executor presents or binds approval.
type preparedControlTool struct {
	controlTool
	prepare func(json.RawMessage) (json.RawMessage, error)
}

func (t preparedControlTool) PrepareCall(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
	return t.prepare(raw)
}

func (t preparedControlTool) Execute(ctx context.Context, id string, raw json.RawMessage, update agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	prepared, err := t.prepare(raw)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	return t.controlTool.Execute(ctx, id, prepared, update)
}

func (t controlTool) Name() string            { return t.name }
func (t controlTool) Description() string     { return t.description }
func (t controlTool) Schema() json.RawMessage { return json.RawMessage(t.schema) }
func (t controlTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// RequiresOperatorConfirmation reports whether this call still needs a person's
// exact approval. Outside ask, consent.go denies any tool that declares the
// requirement, so a static answer would make the manager's whole control plane
// inert in auto mode. tasks_review is the exception: it applies a verdict to a
// worker's delivered work, and that stays a person's decision in every mode.
func (t controlTool) RequiresOperatorConfirmation() bool {
	if !t.confirm {
		return false
	}
	if t.name == "tasks_review" {
		return true
	}
	return t.mode == nil || t.mode.Mode() == permissions.Ask
}
func (t controlTool) Execute(ctx context.Context, id string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if t.RequiresOperatorConfirmation() && !agentcore.OperatorConfirmedFor(ctx, id, t.name, args) {
		return agentcore.AgentToolResult{}, errors.New("this manager action requires exact operator confirmation")
	}
	value, err := t.do(ctx, args)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(string(data))}}, nil
}

func managerTools(m *manager.Manager, project string, metadataOnly bool, mode *permissions.State) []agentcore.AgentTool {
	const taskSchema = `{"type":"object","properties":{"taskId":{"type":"string"}},"required":["taskId"],"additionalProperties":false}`
	const messageSchema = `{"type":"object","properties":{"taskId":{"type":"string"},"body":{"type":"string","maxLength":4096}},"required":["taskId","body"],"additionalProperties":false}`
	const workerSchema = `{"type":"object","properties":{"workerId":{"type":"string"}},"required":["workerId"],"additionalProperties":false}`
	var tools []agentcore.AgentTool
	add := func(name, description, schema string, confirm bool, f func(context.Context, json.RawMessage) (any, error)) {
		tools = append(tools, controlTool{name: name, description: description, schema: schema, confirm: confirm, mode: mode, do: f})
	}
	addPrepared := func(name, description, schema string, f func(context.Context, json.RawMessage) (any, error), prepare func(json.RawMessage) (json.RawMessage, error)) {
		tools = append(tools, preparedControlTool{controlTool{name: name, description: description, schema: schema, confirm: true, mode: mode, do: f}, prepare})
	}
	add("project_context", "Read the current local project directory, default worker template, and built-in template capabilities. No platform registration is needed.", `{"type":"object","additionalProperties":false}`, false, func(context.Context, json.RawMessage) (any, error) {
		return map[string]any{"project": project, "repo": project, "defaultTemplate": defaultWorkerTemplate,
			"templates": map[string][]string{"read-only": {"read"}, "coding": {"read", "write"}}}, nil
	})
	view := func() manager.WorkspaceView {
		v := m.View(time.Now())
		if metadataOnly {
			for i := range v.Workers {
				r := &v.Workers[i]
				r.Goal, r.Step, r.Tests, r.Question, r.Reason, r.Recommendation = "", "", "", "", "", ""
			}
		}
		return v
	}
	publicTask := func(task manager.Task, err error) (any, error) {
		out := map[string]any{"id": task.ID, "status": task.Status, "attempt": task.Attempt,
			"workerId": task.Assignee, "blockedReason": task.BlockedReason}
		if task.Failure != nil {
			out["failure"] = task.Failure
		}
		return out, err
	}
	for _, name := range []string{"workers_list", "tasks_report", "approvals_list"} {
		add(name, "Read the current manager projection. Approvals are read-only; this cannot authorize any tool call.", `{"type":"object","additionalProperties":false}`, false, func(_ context.Context, _ json.RawMessage) (any, error) {
			if name == "approvals_list" {
				return m.Approvals(), nil
			}
			return view(), nil
		})
	}
	add("workers_status", "Read one worker's status and bounded task summary.", workerSchema, false, func(_ context.Context, raw json.RawMessage) (any, error) {
		var args struct{ WorkerID string }
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		for _, row := range view().Workers {
			if row.ID == args.WorkerID {
				return row, nil
			}
		}
		return nil, manager.ErrWorkerNotFound
	})
	add("tasks_status", "Read the facts and available bounded evidence for a task awaiting review or blocked.", taskSchema, false, func(_ context.Context, raw json.RawMessage) (any, error) {
		var args struct{ TaskID string }
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if task, ok := m.Task(args.TaskID); ok {
			return taskDiagnostics(m, task, metadataOnly), nil
		}
		return nil, manager.ErrTaskNotFound
	})
	addPrepared("workers_create", "Create a worker when delegation is useful. workspace defaults to the current Golder workspace when inside one, otherwise to the worker name. project defaults to the local directory shown by project_context (not a platform ID or URL). template defaults to read-only; choose coding only for delegated edits. Requires operator confirmation.", `{"type":"object","properties":{"name":{"type":"string"},"project":{"type":"string"},"workspace":{"type":"string"},"template":{"type":"string"}},"required":["name"],"additionalProperties":false}`, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req manager.CreateWorkerRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		w, err := m.CreateWorker(ctx, req)
		out := map[string]any{"id": w.ID, "instance": w.WorkerInstance, "workspace": w.Workspace,
			"paneId": w.PaneID, "project": w.Project, "template": w.Template,
			"status": w.Status, "reason": w.Reason,
			"dispatchable": w.Status == manager.WorkerReady || w.Status == manager.WorkerIdle}
		if w.Status == manager.WorkerStarting {
			out["nextStep"] = "wait for ready, or call workers_status"
		}
		return out, err
	}, func(raw json.RawMessage) (json.RawMessage, error) {
		// This shape mirrors the public schema, not the larger internal request.
		var a struct {
			Name      string `json:"name"`
			Project   string `json:"project"`
			Template  string `json:"template"`
			Workspace string `json:"workspace,omitempty"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		var err error
		a.Project, err = managerProject(project, resolveDefault(a.Project, project))
		if err != nil {
			return nil, err
		}
		a.Template = resolveDefault(a.Template, defaultWorkerTemplate)
		a.Workspace = resolveDefault(a.Workspace, m.DefaultWorkerWorkspace(a.Name))
		return json.Marshal(a)
	})
	for _, action := range []struct {
		name string
		do   func(context.Context, string) error
	}{{"workers_start", m.StartWorker}, {"workers_stop", m.StopWorker}} {
		add(action.name, "Change the lifecycle of the exact opted-in worker. Requires operator confirmation.", workerSchema, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct{ WorkerID string }
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			return "ok", action.do(ctx, args.WorkerID)
		})
	}
	add("workers_destroy", "Stop and remove exactly this worker instance, not its project or history. Requires operator confirmation.", `{"type":"object","properties":{"workerId":{"type":"string","minLength":1},"instance":{"type":"string","minLength":1},"force":{"type":"boolean"}},"required":["workerId","instance"],"additionalProperties":false}`, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			WorkerID, Instance string
			Force              bool
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if args.Instance == "" {
			return nil, errors.New("worker instance is required")
		}
		return "ok", m.DestroyWorkerInstance(ctx, args.WorkerID, args.Instance, args.Force)
	})
	addPrepared("tasks_create", "Queue a bounded task without starting any worker. Omit repo for a read task; for a write task it defaults to the current project. An explicit repo must be an existing local directory, not a URL.", `{"type":"object","properties":{"goal":{"type":"string","maxLength":4096},"repo":{"type":"string"},"mode":{"enum":["read","write"]}},"required":["goal"],"additionalProperties":false}`, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req manager.CreateTaskRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return publicTask(m.CreateTask(ctx, req))
	}, func(raw json.RawMessage) (json.RawMessage, error) {
		var a struct {
			Goal string `json:"goal"`
			Repo string `json:"repo,omitempty"`
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		a.Mode = resolveDefault(a.Mode, "read")
		if a.Mode == "write" || strings.TrimSpace(a.Repo) != "" {
			var err error
			a.Repo, err = managerProject(project, resolveDefault(a.Repo, project))
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(a)
	})
	add("tasks_assign", "Start an explicitly selected task on a worker. Requires operator confirmation; no permission is transferred.", `{"type":"object","properties":{"taskId":{"type":"string"},"workerId":{"type":"string"}},"required":["taskId","workerId"],"additionalProperties":false}`, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct{ TaskID, WorkerID string }
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		return publicTask(m.AssignTask(ctx, args.TaskID, args.WorkerID))
	})
	for _, name := range []string{"tasks_wait", "tasks_reopen"} {
		add(name, "Wait briefly for a settled task or explicitly reopen one after review, as named by the tool.", taskSchema, name == "tasks_reopen", func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct{ TaskID string }
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			if name == "tasks_reopen" {
				return publicTask(m.ReopenTask(ctx, args.TaskID))
			}
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return publicTask(m.Wait(ctx, args.TaskID))
		})
	}
	add("tasks_review", "Record a human-confirmed task verdict; this does not grant runtime approval.", `{"type":"object","properties":{"taskId":{"type":"string"},"attempt":{"type":"integer","minimum":1},"verdict":{"enum":["approve","needs_changes","reject"]},"comments":{"type":"array","items":{"type":"string"},"maxItems":8},"requestedEvidence":{"type":"array","items":{"type":"string"},"maxItems":8}},"required":["taskId","attempt","verdict"],"additionalProperties":false}`, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			TaskID string
			manager.ReviewRequest
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		return publicTask(m.ReviewTask(ctx, args.TaskID, args.ReviewRequest))
	})
	for _, action := range []struct{ name, kind string }{{"workers_send", "send"}, {"workers_advise", "advice"}, {"tasks_request_evidence", "evidence"}, {"workers_ask", "ask"}} {
		add(action.name, "Send a bounded message or question to the exact task; nothing is sent through a terminal.", messageSchema, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct{ TaskID, Body string }
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			if action.kind == "ask" {
				task, ok := m.Task(args.TaskID)
				if !ok {
					return nil, manager.ErrTaskNotFound
				}
				return publicTask(m.AskWorker(ctx, manager.QuestionRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Body: args.Body}))
			}
			return publicTask(m.SendMessage(ctx, args.TaskID, action.kind, args.Body))
		})
	}
	add("tasks_answer", "Answer a worker question, never a tool approval. Requires operator confirmation.", `{"type":"object","properties":{"taskId":{"type":"string"},"questionId":{"type":"string"},"answer":{"type":"string","maxLength":4096},"reject":{"type":"boolean"}},"required":["taskId","questionId","answer"],"additionalProperties":false}`, true, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req manager.AnswerRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return publicTask(m.AnswerQuestion(ctx, req))
	})
	add("paths_list", "List manager-scoped path grants. Grants are limited to each worker's project path.", `{"type":"object","additionalProperties":false}`, false, func(context.Context, json.RawMessage) (any, error) {
		return m.AllPathGrants(), nil
	})
	add("paths_grant", "Grant read, write, or execute/trust inside the selected worker's project. Applies to the next task assignment or reopen. Requires operator confirmation.", `{"type":"object","properties":{"path":{"type":"string"},"capabilities":{"type":"string","description":"r, w, e, rw, rwe, read, write, execute, or full"},"scope":{"enum":["dir","file"]},"workerId":{"type":"string"}},"required":["workerId","path","capabilities"],"additionalProperties":false}`, true, func(_ context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Path         string
			Capabilities string
			Scope        string
			WorkerID     string
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		return m.GrantPath(args.WorkerID, args.Path, args.Capabilities, args.Scope)
	})
	add("paths_revoke", "Revoke a manager path grant inside the selected worker's project. Requires operator confirmation.", `{"type":"object","properties":{"path":{"type":"string"},"workerId":{"type":"string"}},"required":["workerId","path"],"additionalProperties":false}`, true, func(_ context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Path     string
			WorkerID string
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		return "ok", m.RevokePath(args.WorkerID, args.Path)
	})
	return tools
}

func resolveDefault(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

// taskDiagnostics is the single read that answers "what happened to this task".
// It carries bounded facts and redacted evidence only — never a transcript — so
// a caller does not have to cross-reference workers_status to explain a failure.
func taskDiagnostics(m *manager.Manager, task manager.Task, metadataOnly bool) map[string]any {
	out := map[string]any{
		"id": task.ID, "status": task.Status, "attempt": task.Attempt,
		"workerId": task.Assignee, "blockedReason": task.BlockedReason,
		"step": task.Progress.Step, "lastTool": task.Progress.LastTool,
		"tokens": task.Progress.Tokens, "files": len(task.Progress.FilesChanged),
		"updatedAt": task.UpdatedAt,
	}
	if task.Failure != nil {
		out["failure"] = task.Failure
	}
	if worker, ok := m.WorkersByID(task.Assignee); ok {
		out["workerStatus"], out["workerReason"] = worker.Status, worker.Reason
		out["workerLastError"], out["workerLastSeenAt"] = worker.LastError, worker.LastSeenAt
	}
	if !metadataOnly {
		out["goal"] = manager.Brief(task.Goal, 512)
		out["tests"] = manager.Brief(task.Progress.Tests, 200)
		if n := len(task.Evidence); n > 0 {
			if last := task.Evidence[n-1]; last.Redacted {
				out["lastEvidence"] = map[string]string{
					"kind": last.Kind, "summary": manager.Brief(last.Summary, 800), "source": last.Source}
			}
		}
	}
	return out
}
