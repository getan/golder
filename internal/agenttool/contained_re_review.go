package agenttool

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

type containedDispatch func(context.Context, agentcore.AgentTool, agentcore.AgentToolCall, json.RawMessage, agentcore.EmitFunc) (agentcore.AgentToolResult, error, bool)

// reviewContainedResult never retries a command which may have run. A host
// gate may return one exact-call Direct decision only for a PTY failure proven
// to have happened before launch and without an uncertain resource reservation.
func reviewContainedResult(ctx, executionCtx context.Context, cfg ToolExecutorConfig, tool agentcore.AgentTool, call agentcore.AgentToolCall, args json.RawMessage, result agentcore.AgentToolResult, isError bool, emit agentcore.EmitFunc) (agentcore.AgentToolResult, bool) {
	return reviewContainedResultWith(ctx, executionCtx, cfg, tool, call, args, result, isError, emit, runTool)
}

func reviewContainedResultWith(ctx, executionCtx context.Context, cfg ToolExecutorConfig, tool agentcore.AgentTool, call agentcore.AgentToolCall, args json.RawMessage, result agentcore.AgentToolResult, isError bool, emit agentcore.EmitFunc, dispatch containedDispatch) (agentcore.AgentToolResult, bool) {
	if cfg.ContainedReReview == nil {
		return result, isError
	}
	background := call.Name == "write_stdin"
	var bash *BashTool
	if call.Name == "bash" {
		var ok bool
		if bash, ok = tool.(*BashTool); !ok {
			return result, isError
		}
	} else if background {
		if _, ok := tool.(*WriteStdinTool); !ok {
			return result, isError
		}
	} else {
		return result, isError
	}
	prepared := call
	original := append(json.RawMessage(nil), args...)
	prepared.Arguments = append(json.RawMessage(nil), original...)
	review := safeContainedReReview(executionCtx, cfg.ContainedReReview, prepared, result, isError, background || cfg.ResourceAdmission != nil)
	if review == nil {
		return result, isError
	}
	if !background && review.Retry != nil && dispatch != nil && bytes.Equal(prepared.Arguments, original) && canRetryUnstarted(ctx, executionCtx, cfg, bash, original, result, isError, review.Retry) {
		retryCtx := containedRetryContext(ctx, review.Retry)
		// The one reviewed attempt is dispatched once, never through the generic
		// transient-error retry loop. No earlier user command was started.
		retried, _, retryError := dispatch(retryCtx, tool, prepared, original, emit)
		noteResourceStop(retryCtx, tool, retried, retryError)
		if r := cfg.redactor(); r != nil {
			retried = r.ToolResult(call.Name, retried)
			retryError = retryError || retried.IsError
		}
		retried.Content = append(retried.Content, agentcore.NewTextContent(review.Note+" [one reviewed outside-sandbox attempt was dispatched; it was not automatically repeated.]"))
		return retried, retryError
	}
	if review.Note != "" {
		note := review.Note
		if review.Retry != nil {
			note += " [the retry was not dispatched because the safety conditions changed.]"
		}
		result.Content = append(result.Content, agentcore.NewTextContent(note))
	}
	return result, isError
}

func safeContainedReReview(ctx context.Context, fn agentcore.ContainedReReviewFunc, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError, guarded bool) (review *agentcore.ContainedReReview) {
	defer func() {
		if recover() != nil {
			review = nil // a failed reviewer is never an execution grant
		}
	}()
	return fn(ctx, call, result, isError, guarded)
}

func canRetryUnstarted(ctx, executionCtx context.Context, cfg ToolExecutorConfig, tool *BashTool, args json.RawMessage, result agentcore.AgentToolResult, isError bool, decision *agentcore.BeforeToolCallDecision) bool {
	if ctx.Err() != nil || executionCtx.Err() != nil || cfg.ResourceAdmission != nil || tool == nil || tool.Permissions == nil || tool.Permissions.Mode() != permissions.Auto || tool.ForceSandbox || tool.InspectOnly || !isError || decision == nil || decision.Block || !decision.Direct || decision.Sandbox || agentcore.SandboxRequestedFromContext(ctx) {
		return false
	}
	auth, ok := agentcore.AuthorizationFromContext(executionCtx)
	if !ok || auth.Mode != "auto" || auth.Reason != "reviewer_contained" || !auth.EscapeRequested || auth.EscapeGranted {
		return false
	}
	if decision.Authorization == nil || decision.Authorization.Mode != "auto" || !decision.Authorization.EscapeRequested || !decision.Authorization.EscapeGranted {
		return false
	}
	var request bashToolArgs
	if json.Unmarshal(args, &request) != nil || !request.TTY || !strings.EqualFold(strings.TrimSpace(request.SandboxPermissions), sandboxPermissionEscalated) {
		return false
	}
	details, _ := result.Details.(map[string]any)
	pty, _ := details["ptyUnavailable"].(bool)
	started, hasStarted := details["commandStarted"].(bool)
	return pty && hasStarted && !started && details["intendedEnvelope"] == "sandbox" && details["code"] != "cleanup_incomplete" && details["resource"] == nil
}

func containedRetryContext(ctx context.Context, decision *agentcore.BeforeToolCallDecision) context.Context {
	ctx = agentcore.WithExternalToolAuthorization(ctx)
	ctx = agentcore.WithDirectGrant(ctx)
	if decision.Network {
		ctx = agentcore.WithNetworkGrant(ctx)
	}
	if decision.ReadGrant != "" {
		ctx = agentcore.WithReadGrant(ctx, decision.ReadGrant)
	}
	if decision.WriteGrant != "" {
		ctx = agentcore.WithWriteGrant(ctx, decision.WriteGrant)
	}
	if decision.ExecutionBinding != "" {
		ctx = agentcore.WithExecutionBinding(ctx, decision.ExecutionBinding)
	}
	if decision.Toolchain != nil {
		ctx = agentcore.WithToolchainGrant(ctx, *decision.Toolchain)
	}
	if decision.Authorization != nil {
		ctx = agentcore.WithAuthorizationDecision(ctx, *decision.Authorization)
	}
	return ctx
}
