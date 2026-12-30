package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/patch"
	"github.com/getan/golder/internal/permissions"
)

func validateWriteScope(scope manager.WriteScope, project string) error {
	switch scope.Mode {
	case "", "read":
		return nil
	case "write":
		if scope.LeaseID != "" && time.Now().Before(scope.LeaseExpiresAt) && scope.Repo != "" && permissions.InsideResolved(scope.Repo, project) {
			return nil
		}
	}
	return errors.New("manager-worker: invalid or expired write lease")
}

func scopedTools(tools []agentcore.AgentTool, scope manager.WriteScope) []agentcore.AgentTool {
	var admitted []agentcore.AgentTool
	for _, tool := range tools {
		switch tool.Name() {
		case "read", "grep", "find", "view_image", "todo", "get_context_remaining", "new_context",
			"bash", "write_stdin", "websearch", "webfetch", "tuios", "workspace", "browser",
			"schedule_create", "schedule_list", "schedule_delete",
			"manager_ask", "manager_answer", "manager_explain", "board_post", "task_evidence", "task_progress", "task_submit_review":
			admitted = append(admitted, tool)
		case "apply_patch":
			if scope.Mode == "write" {
				admitted = append(admitted, tool)
			}
		}
	}
	return admitted
}

func scopeGate(scope manager.WriteScope, project string, next agentcore.BeforeToolCallFunc) agentcore.BeforeToolCallFunc {
	return scopeGateForTask(manager.Task{WriteScope: scope}, project, next)
}

func scopeGateForTask(task manager.Task, project string, next agentcore.BeforeToolCallFunc) agentcore.BeforeToolCallFunc {
	scope := task.WriteScope
	enforcePathGrants := len(task.PathGrants) > 0
	deny := func(reason string) *agentcore.BeforeToolCallDecision {
		content := agentcore.ContentList{agentcore.NewTextContent(reason)}
		return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
	}
	return func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if ctx.Err() != nil {
			return deny("The task has been cancelled or its lease expired.")
		}
		if paths, ok := readToolPaths(call); ok {
			for _, path := range paths {
				target, err := permissions.AbsAgainst(project, path)
				if err != nil || !permissions.InsideResolved(project, target) {
					return deny("The read target is outside the worker project path.")
				}
			}
		}
		if call.Name == "apply_patch" {
			if scope.Mode != "write" || validateWriteScope(scope, project) != nil {
				return deny("No active repository write lease.")
			}
			if enforcePathGrants && !grants.Allows(project, grants.Execute) {
				return deny("The project is not trusted; ask the manager to grant execute/trust for this path.")
			}
			var args struct{ Patch, Input string }
			if err := json.Unmarshal(call.Arguments, &args); err != nil {
				return deny("Invalid patch arguments.")
			}
			if strings.TrimSpace(args.Patch) == "" {
				args.Patch = args.Input
			}
			ops, err := patch.Parse(args.Patch)
			if err != nil {
				return deny("Invalid patch.")
			}
			for _, op := range ops {
				for _, path := range []string{op.Path, op.MoveTo} {
					if path == "" {
						continue
					}
					target, err := permissions.AbsAgainst(project, path)
					if err != nil || !permissions.InsideResolved(scope.Repo, target) || !permissions.InsideResolved(project, target) {
						return deny("The patch targets a path outside the project or the leased repository.")
					}
					if enforcePathGrants && !grants.Allows(target, grants.Write) {
						return deny("The patch target has no manager write grant.")
					}
				}
			}
		}
		if next != nil {
			return next(ctx, call)
		}
		return nil
	}
}

func readToolPaths(call agentcore.AgentToolCall) ([]string, bool) {
	switch call.Name {
	case "read", "view_image":
		var args struct{ Path string }
		if json.Unmarshal(call.Arguments, &args) != nil || args.Path == "" {
			return nil, false
		}
		return []string{args.Path}, true
	case "grep", "find":
		var args struct{ Path json.RawMessage }
		if json.Unmarshal(call.Arguments, &args) != nil || len(args.Path) == 0 {
			return []string{"."}, true
		}
		var one string
		if json.Unmarshal(args.Path, &one) == nil {
			if one == "" {
				one = "."
			}
			return []string{one}, true
		}
		var many []string
		if json.Unmarshal(args.Path, &many) == nil {
			if len(many) == 0 {
				return []string{"."}, true
			}
			return many, true
		}
	}
	return nil, false
}
