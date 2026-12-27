// This file implements the three-phase tool execution (US-004): prepare →
// execute → finalize, with the beforeToolCall / afterToolCall hooks. It mirrors
// pi's agent-loop tool handling: a tool call is looked up in the registry, its
// arguments are (optionally) prepared and schema-validated, the beforeToolCall
// hook may block it, the tool runs (streaming partial updates), and the
// afterToolCall hook may override the result field-by-field (no deep merge).
//
// Every failure mode (unknown tool, validation failure, block, abort, tool
// error/panic) is turned into an error tool result rather than a Go error, so
// the loop always has a ToolResultMessage to feed back to the model.
package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/resourceguard"
)

// toolResultMaxBytes is the executor-layer budget for a single tool result's
// combined text, applied uniformly to EVERY tool right before its result enters
// the AgentToolResult / message list. Individual tools also impose their own,
// stricter inner caps (read: readToolMaxLines, search: searchMaxResults,
// webfetch: webFetchMaxBytes, bash: bashMaxOutputBytes); those still run first
// and clip a tool below this outer budget. This budget is the last line of
// defense so a tool with no (or a looser) inner cap cannot blow the model's
// context. Override per-executor via ToolExecutorConfig.MaxResultBytes.
const toolResultMaxBytes = 100_000

// ToolExecutorConfig holds the registry and the optional per-phase hooks. Every
// hook is optional (nil = default behavior).
type ToolExecutorConfig struct {
	Registry          *ToolRegistry
	PrepareArguments  agentcore.PrepareArgumentsFunc
	BeforeToolCall    agentcore.BeforeToolCallFunc
	AfterToolCall     agentcore.AfterToolCallFunc
	ContainedReReview agentcore.ContainedReReviewFunc
	// SkillReadName labels read results from the session's Skill catalog. It
	// does not participate in tool selection, validation, or authorization.
	SkillReadName func(json.RawMessage) string
	// BeginToolCall is an optional host-side admission barrier. It runs before
	// preparation and returns a release function for the entire call. A host can
	// stop admitting calls and wait for already admitted calls to finish.
	BeginToolCall func(context.Context, agentcore.AgentToolCall) (func(), error)
	// ResourceAdmission reserves external-command capacity before the gate runs.
	ResourceAdmission ResourceAdmission
	// GateChain, when set, is published onto every tool call's context so a tool
	// that spawns a derived run (the sub-agent tool) hands the child the same
	// gates instead of building its own. It carries the gate seams plus the
	// authorization snapshot a run across a process boundary needs; nil means
	// the run has nothing to inherit.
	//
	// BeforeToolCall/AfterToolCall above remain the seams this executor runs;
	// GateChain is the pair a CHILD runs. A driver wires both from the session's
	// assembled gates (run.Gates.Install), so the interactive chain and the
	// inherited chain cannot drift apart.
	GateChain *agentcore.ToolGateChain
	// Elicitation presents an extension's MCP elicitation/create question to
	// the interactive driver while its tool call is in flight. Nil means this
	// run has no interactive user (headless, a sub-agent) and extensions fall
	// back to their own confirmation flow.
	Elicitation agentcore.ElicitationFunc
	// MaxResultBytes overrides the executor-layer per-result text budget. Zero
	// (the default) uses toolResultMaxBytes; a negative value disables the
	// budget entirely.
	MaxResultBytes int
	// MaxToolRetries overrides the number of RETRIES for a transient tool error
	// (see isRetryableToolError). Zero (the default) uses maxToolRetries; a
	// negative value disables retrying (a single attempt). Mirrors the
	// MaxResultBytes sentinel convention.
	MaxToolRetries int
	// Redactor overrides the process-wide redactor (redact.Default()). Tests and
	// embedders use it to pin one engine; nil means "use the process default".
	Redactor *redact.Redactor
}

// redactor resolves the engine this executor should use.
func (c ToolExecutorConfig) redactor() *redact.Redactor {
	if c.Redactor != nil {
		return c.Redactor
	}
	return redact.Default()
}

// executeToolCall runs one tool call through prepare → execute → finalize and
// returns the resulting ToolResultMessage plus whether the batch should
// terminate. emit may be nil (no events). It never returns a Go error: every
// failure is encoded into the returned message with IsError=true.
func executeToolCall(ctx context.Context, cfg ToolExecutorConfig, call agentcore.AgentToolCall, emit agentcore.EmitFunc) (agentcore.ToolResultMessage, bool) {
	baseCtx := agentcore.WithToolCallID(ctx, call.ID)
	if ResourceStopRequested(baseCtx) {
		return finalizeToolCall(baseCtx, cfg, call, call.Arguments, errorResult("resourceguard: task stopped; this call was not executed"), true, emit)
	}
	ctx, cancelResource := resourceStopContext(baseCtx)
	defer cancelResource()
	if cfg.ResourceAdmission != nil {
		ctx = context.WithValue(ctx, resourceAdmissionKey{}, cfg.ResourceAdmission)
	}
	if cfg.BeginToolCall != nil {
		release, err := cfg.BeginToolCall(ctx, call)
		if err != nil {
			return finalizeToolCall(baseCtx, cfg, call, call.Arguments, errorResult(err.Error()), true, emit)
		}
		if release != nil {
			defer release()
		}
	}
	if call.Name == "bash" && cfg.ResourceAdmission != nil {
		scope, _ := resourceguard.ScopeFromContext(ctx)
		guard, err := cfg.ResourceAdmission.Acquire(ctx, scope)
		if err != nil {
			if baseCtx.Err() == nil && !ResourceStopRequested(baseCtx) {
				markResourceStop(ctx, "resource_unavailable")
			}
			return finalizeToolCall(baseCtx, cfg, call, call.Arguments, errorResult("resourceguard: admission unavailable; command was not started; guardian reservation state may need inspection: "+err.Error()), true, emit)
		}
		if guard == nil {
			markResourceStop(ctx, "resource_unavailable")
			return finalizeToolCall(baseCtx, cfg, call, call.Arguments, errorResult("resourceguard: admission returned no reservation; command was not started"), true, emit)
		}
		ticket := &resourceTicket{guard: guard}
		defer ticket.release()
		ctx = context.WithValue(ctx, resourceTicketKey{}, ticket)
		if ctx.Err() != nil || ResourceStopRequested(baseCtx) {
			return finalizeToolCall(baseCtx, cfg, call, call.Arguments, errorResult("resourceguard: task stopped before authorization; command was not executed"), true, emit)
		}
	}
	// 1. prepare: lookup, prepareArguments, validate, beforeToolCall.
	// execCtx starts as ctx and is derived when the beforeToolCall decision
	// asks for sandbox isolation; the tool executes against execCtx so the
	// requirement reaches the execution layer.
	tool, args, execCtx, prep, isError := prepareToolCall(ctx, cfg, call)
	if prep != nil {
		// Prepare short-circuited (unknown tool / prepare error / validation /
		// block / abort): finalize the error result without executing.
		if args == nil {
			args = call.Arguments
		}
		return finalizeToolCall(baseCtx, cfg, call, args, *prep, isError, emit)
	}
	if execCtx.Err() != nil || ResourceStopRequested(baseCtx) {
		return finalizeToolCall(baseCtx, cfg, call, args, errorResult("resourceguard: task stopped before execution; call was not executed"), true, emit)
	}

	// 2. execute.
	if emit != nil {
		if err := emit(ctx, agentcore.ToolExecutionStartEvent{ToolCallID: call.ID, ToolName: call.Name, Args: args}); err != nil {
			return errorToolResult(call, "aborted before execution: "+err.Error()), false
		}
	}
	// A write tool may be asked to persist a value the model only ever saw as a
	// placeholder. Expand it here, after the start event (which must stay
	// redacted), and only for the two file-writing tools: expanding a token in a
	// shell command would turn the placeholder into an exfiltration oracle.
	execArgs := args
	if r := cfg.redactor(); r != nil && (call.Name == "write" || call.Name == "apply_patch") {
		if restored, n := r.RestoreJSON(string(execArgs)); n > 0 {
			execArgs = json.RawMessage(restored)
		}
	}
	result, isError := runToolWithRetry(execCtx, cfg, tool, call, execArgs, emit)
	noteResourceStop(execCtx, tool, result, isError)
	if r := cfg.redactor(); r != nil {
		result = r.ToolResult(call.Name, result)
		isError = isError || result.IsError
	}
	result, isError = reviewContainedResult(ctx, execCtx, cfg, tool, call, execArgs, result, isError, emit)
	if note := repairNoteFrom(execCtx); note != "" {
		result.Content = append(result.Content, agentcore.NewTextContent("\n\nnote: "+note))
	}

	// 3. finalize: afterToolCall overrides.
	return finalizeToolCall(baseCtx, cfg, call, args, result, isError, emit)
}

// prepareToolCall performs the prepare phase. On success it returns the tool and
// the (possibly rewritten) arguments with a nil result. On any short-circuit it
// returns a non-nil *AgentToolResult and the isError flag.
func prepareToolCall(ctx context.Context, cfg ToolExecutorConfig, call agentcore.AgentToolCall) (agentcore.AgentTool, json.RawMessage, context.Context, *agentcore.AgentToolResult, bool) {
	execCtx := ctx
	if ctx.Err() != nil {
		r := errorResult(fmt.Sprintf("tool %q aborted before execution", call.Name))
		return nil, nil, ctx, &r, true
	}

	// The gate chain rides with the call, before any decision can rewrite it:
	// a derived run (sub-agent) reads it back through
	// agentcore.ToolGatesFromContext and runs under the same gates the session
	// installed for this call. Publishing here - rather than at the loop or the
	// driver - means every dispatch inherits, including nested ones.
	if cfg.GateChain != nil {
		execCtx = agentcore.WithToolGates(execCtx, cfg.GateChain)
	}
	if cfg.Elicitation != nil {
		execCtx = agentcore.WithElicitation(execCtx, cfg.Elicitation)
	}

	// Registry lookup.
	tool, ok := cfg.Registry.Get(call.Name)
	if !ok {
		r := errorResult(fmt.Sprintf("unknown tool %q", call.Name))
		return nil, nil, ctx, &r, true
	}

	// prepareArguments (optional).
	args := call.Arguments
	if cfg.PrepareArguments != nil {
		prepared, err := cfg.PrepareArguments(ctx, call.Name, args)
		if err != nil {
			r := errorResult(fmt.Sprintf("prepareArguments for %q failed: %v", call.Name, err))
			return nil, nil, ctx, &r, true
		}
		args = prepared
	}

	// JSON Schema validation. A call whose only problem is a harmless foreign
	// metadata field is repaired once here instead of being bounced back to the
	// model for a full round trip; the note rides with execCtx and is attached
	// to the result so the rewrite stays visible.
	if errs := cfg.Registry.Validate(call.Name, args); len(errs) > 0 {
		repaired, notes, ok := cfg.Registry.RepairUnknownFields(call.Name, args)
		if !ok {
			r := ValidationErrorResult(call.Name, errs)
			return nil, nil, ctx, &r, true
		}
		args = repaired
		execCtx = withRepairNote(execCtx, strings.Join(notes, "; "))
	}

	// Pin broker targets before review. A focus/tab change must not redirect an
	// approved action. Preparers may resolve identity, never perform the action.
	if p, ok := tool.(interface {
		PrepareCall(context.Context, json.RawMessage) (json.RawMessage, error)
	}); ok {
		prepared, err := p.PrepareCall(ctx, args)
		if err != nil {
			r := errorResult(err.Error())
			if _, browser := tool.(*BrowserTool); browser {
				r = browserError(err)
			}
			return nil, nil, ctx, &r, true
		}
		if errs := cfg.Registry.Validate(call.Name, prepared); len(errs) > 0 {
			r := ValidationErrorResult(call.Name, errs)
			return nil, nil, ctx, &r, true
		}
		args = prepared
	}
	if cfg.BeforeToolCall != nil {
		// The proof is host-derived from the concrete implementation, bound to
		// this validated call, and cleared even for an unrecognized tool.
		execCtx = agentcore.WithBuiltinReview(execCtx, builtinReviewName(tool), args)
		if p, ok := tool.(interface {
			ReviewEvidence(context.Context, json.RawMessage) (agentcore.ToolReviewEvidence, error)
		}); ok {
			evidence, err := p.ReviewEvidence(ctx, args)
			if err != nil {
				r := errorResult(err.Error())
				if _, browser := tool.(*BrowserTool); browser {
					r = browserError(err)
				}
				return nil, nil, ctx, &r, true
			}
			execCtx = agentcore.WithToolReviewEvidence(execCtx, call.Name, args, evidence)
		}
	}
	// beforeToolCall gate sees the final, already-validated arguments.
	requireOperator := false
	if t, ok := tool.(interface{ RequiresOperatorConfirmation() bool }); ok {
		requireOperator = t.RequiresOperatorConfirmation()
	}
	if t, ok := tool.(interface{ RequiresOperatorConfirmationFor(json.RawMessage) bool }); ok {
		requireOperator = requireOperator || t.RequiresOperatorConfirmationFor(args)
	}
	requirePolicy := false
	if t, ok := tool.(interface{ RequiresPolicyApproval() bool }); ok {
		requirePolicy = t.RequiresPolicyApproval()
	}
	if cfg.BeforeToolCall != nil {
		if dec := cfg.BeforeToolCall(execCtx, agentcore.AgentToolCall{ID: call.ID, Name: call.Name, Arguments: args, RequireOperatorConfirmation: requireOperator, RequirePolicyApproval: requirePolicy}); dec != nil {
			if dec.Block {
				r := agentcore.AgentToolResult{}
				if dec.Content != nil {
					r.Content = *dec.Content
				} else {
					r.Content = agentcore.ContentList{agentcore.NewTextContent(fmt.Sprintf("tool %q blocked by beforeToolCall", call.Name))}
				}
				if dec.Details != nil {
					r.Details = *dec.Details
				}
				if dec.Authorization != nil {
					details, _ := r.Details.(map[string]any)
					if details == nil {
						details = map[string]any{}
					}
					details["authorization"] = *dec.Authorization
					r.Details = details
					r.Content = append(r.Content, agentcore.NewTextContent("[authorization: "+dec.Authorization.Reason+"; source="+dec.Authorization.Source+"]"))
				}
				if _, ok := tool.(*BrowserTool); ok {
					if note := browserReviewDenialDiagnostic(execCtx, call.Name, args); note != "" {
						r.Content = append(r.Content, agentcore.NewTextContent(note))
					}
				}
				return nil, args, ctx, &r, true
			}
			// Sandbox request (judge Contain tier / reviewer-failure containment):
			// publish it for the executing tool. A tool that cannot isolate must
			// refuse; the bash tool translates it into the sandbox-exec argv.
			if dec.Sandbox {
				execCtx = agentcore.WithSandboxRequest(execCtx)
			}
			if dec.Toolchain != nil {
				execCtx = agentcore.WithToolchainGrant(execCtx, *dec.Toolchain)
			}
			if dec.Authorization != nil {
				execCtx = agentcore.WithAuthorizationDecision(execCtx, *dec.Authorization)
			}
			if dec.Network {
				execCtx = agentcore.WithNetworkGrant(execCtx)
			}
			if dec.OperatorConfirmed {
				execCtx = agentcore.WithOperatorConfirmation(execCtx, call.ID, call.Name, args)
			}
			if dec.PolicyApproved {
				execCtx = agentcore.WithPolicyApproval(execCtx, call.ID, call.Name, args)
			}
			if dec.HostControl {
				execCtx = agentcore.WithHostControlGrant(execCtx)
			}
			if dec.Direct {
				execCtx = agentcore.WithDirectGrant(execCtx)
			}
			if dec.ExecutionBinding != "" && dec.Direct && !dec.Sandbox {
				execCtx = agentcore.WithExecutionBinding(execCtx, dec.ExecutionBinding)
			}
			if dec.BrowserRuntime && !dec.Sandbox {
				execCtx = agentcore.WithBrowserRuntimeGrant(execCtx)
			}
			// The gate's envelope decision: this call's whole effect is readable
			// from its text, so it may run outside the OS sandbox. Never set
			// beside Sandbox — a gate that asked for containment gets it.
			if dec.Bare && !dec.Sandbox {
				execCtx = agentcore.WithBareEnvelope(execCtx, dec.BareReason)
			}
			// One-call read grant (the user allowed a single read outside the
			// workspace): publish it for the executing tool, which honours it
			// once for this call only.
			if dec.ReadGrant != "" {
				execCtx = agentcore.WithReadGrant(execCtx, dec.ReadGrant)
			}
			// One-call write grant (the user allowed a single write outside the
			// workspace): published for the executing tool, which honours it once.
			if dec.WriteGrant != "" {
				execCtx = agentcore.WithWriteGrant(execCtx, dec.WriteGrant)
			}
		}
		execCtx = agentcore.WithExternalToolAuthorization(execCtx)
	}
	if requireOperator && !agentcore.OperatorConfirmedFor(execCtx, call.ID, call.Name, args) {
		r := errorResult("this tool requires an exact operator confirmation; not executed")
		return nil, nil, ctx, &r, true
	}
	if requirePolicy && !agentcore.PolicyApprovedFor(execCtx, call.ID, call.Name, args) {
		r := errorResult("this tool requires exact-call authorization by the host policy; not executed")
		return nil, nil, ctx, &r, true
	}

	return tool, args, execCtx, nil, false
}

// repairNoteKey carries the note a repaired call produces during prepare to
// the result the model reads after execute. It lives on the execution context
// rather than in the prepare signature because every early return in prepare
// would otherwise have to thread it.
type repairNoteKey struct{}

func withRepairNote(ctx context.Context, note string) context.Context {
	return context.WithValue(ctx, repairNoteKey{}, note)
}

func repairNoteFrom(ctx context.Context) string {
	note, _ := ctx.Value(repairNoteKey{}).(string)
	return note
}

// runToolWithRetry wraps runTool with the classified, bounded retry policy at
// the single tool-execution seam so EVERY tool gets uniform resilience. It only
// retries when runTool surfaces a non-nil Go error (transport/agent-error path)
// AND isRetryableToolError says that error is transient; a (result, nil) is
// done regardless of the result's IsError flag (a tool's own terminal result is
// never retried). Retries are capped by toolRetryCap and separated by a small
// backoff. Context cancellation short-circuits immediately: a cancelled/expired
// outer ctx is never retried.
func runToolWithRetry(ctx context.Context, cfg ToolExecutorConfig, tool agentcore.AgentTool, call agentcore.AgentToolCall, args json.RawMessage, emit agentcore.EmitFunc) (agentcore.AgentToolResult, bool) {
	retryCap := toolRetryCap(cfg.MaxToolRetries)
	if call.Name == "bash" && cfg.ResourceAdmission != nil {
		// A reservation can transfer to one process only. A retry could repeat
		// side effects or run without the already-consumed reservation.
		retryCap = 0
	}

	var lastResult agentcore.AgentToolResult
	var lastIsError bool
	for attempt := 0; attempt <= retryCap; attempt++ {
		result, err, isError := runTool(ctx, tool, call, args, emit)
		if err == nil {
			// Execute returned (result, nil): terminal success regardless of
			// the result's own IsError flag. Done, no retry.
			return result, isError
		}

		lastResult, lastIsError = result, isError

		// Do not retry if the outer context is done (Canceled or its deadline
		// has passed) — a dead context means stop.
		if ctx.Err() != nil {
			break
		}
		// Only transient errors are retried, and only if we have budget left.
		if attempt >= retryCap || !isRetryableToolError(err) {
			break
		}
		// Small backoff; abort the wait early if ctx dies mid-sleep.
		if !waitToolRetryBackoff(ctx, attempt) {
			break
		}
	}
	return lastResult, lastIsError
}

// runTool executes the tool, recovering a panic into an error. It returns the
// shaped error result, the raw error (nil on success), and the isError flag.
// The raw error is surfaced so the caller can classify it for retry; on success
// err is nil even if the result itself carries IsError semantics.
func runTool(ctx context.Context, tool agentcore.AgentTool, call agentcore.AgentToolCall, args json.RawMessage, emit agentcore.EmitFunc) (result agentcore.AgentToolResult, rawErr error, isError bool) {
	defer func() {
		if r := recover(); r != nil {
			result = errorResult(fmt.Sprintf("tool %q panicked: %v", call.Name, r))
			rawErr = toolPanic{value: r}
			isError = true
		}
	}()

	onUpdate := func(partial agentcore.AgentToolResult) {
		if emit == nil {
			return
		}
		_ = emit(ctx, agentcore.ToolExecutionUpdateEvent{ToolCallID: call.ID, ToolName: call.Name, PartialResult: partial})
	}

	res, err := tool.Execute(ctx, call.ID, args, onUpdate)
	if err != nil {
		// A tool may return a shaped result together with an error: bash does
		// exactly that for a failed command, carrying the envelope (sandbox vs
		// bare) in Details so the card can still say where it ran. Keep that
		// metadata while replacing the content with the established error text.
		out := errorResult(fmt.Sprintf("tool %q failed: %v", call.Name, err))
		out.Details = res.Details
		return out, err, true
	}
	// A tool may report a failure through its result instead of an error (a
	// refused command, a patch that did not apply). Carry that flag through:
	// it is what marks the card and the tool message as an error.
	return res, nil, res.IsError
}

// finalizeToolCall applies the afterToolCall hook (field-level override, no deep
// merge), emits the tool_execution_end event, and builds the ToolResultMessage.
// It returns the message and whether this result requests termination.
func finalizeToolCall(ctx context.Context, cfg ToolExecutorConfig, call agentcore.AgentToolCall, args json.RawMessage, result agentcore.AgentToolResult, isError bool, emit agentcore.EmitFunc) (agentcore.ToolResultMessage, bool) {
	if cfg.AfterToolCall != nil {
		if ov := cfg.AfterToolCall(ctx, call, result, isError); ov != nil {
			if ov.Content != nil {
				result.Content = *ov.Content
			}
			if ov.Details != nil {
				result.Details = *ov.Details
			}
			if ov.Terminate != nil {
				result.Terminate = ov.Terminate
			}
			if ov.IsError != nil {
				isError = *ov.IsError
			}
		}
	}

	// Result-shaping seam: every tool's output funnels through here before it
	// becomes a ToolResultMessage, so this is the single point where the
	// executor-layer byte budget is enforced uniformly for ALL tools.
	result.Content = clipToolResultContent(result.Content, cfg.MaxResultBytes)
	if call.Name == "read" && cfg.SkillReadName != nil {
		if name := cfg.SkillReadName(args); name != "" {
			details, _ := result.Details.(map[string]any)
			annotated := make(map[string]any, len(details)+1)
			for k, v := range details {
				annotated[k] = v
			}
			annotated["skillName"] = name
			result.Details = annotated
		}
	}

	if emit != nil {
		_ = emit(ctx, agentcore.ToolExecutionEndEvent{ToolCallID: call.ID, ToolName: call.Name, Result: result, IsError: isError})
	}

	terminate := result.Terminate != nil && *result.Terminate
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Content:    result.Content,
		Details:    result.Details,
		IsError:    isError,
	}, terminate
}

// errorResult builds an error AgentToolResult carrying a single text block.
func errorResult(msg string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(msg)},
		IsError: true,
	}
}

// clipToolResultContent enforces the executor-layer byte budget on a tool
// result's text, uniformly for every tool. budget<=0 with the sentinel meaning:
// 0 => toolResultMaxBytes default, <0 => disabled. Non-text blocks (e.g. images)
// pass through untouched and keep their order; the combined text of all text
// blocks is measured against the budget and, when over, collapsed into a single
// truncated text block via truncateToBudget (head + "[truncated N bytes]" +
// tail, matching the bash idiom). Per-tool inner caps have already run, so this
// only bites when a tool's own cap is looser or absent.
func clipToolResultContent(content agentcore.ContentList, cfgMax int) agentcore.ContentList {
	budget := cfgMax
	if budget == 0 {
		budget = toolResultMaxBytes
	}
	if budget < 0 {
		return content
	}

	total := 0
	textBlocks := 0
	for _, c := range content {
		if t, ok := c.(agentcore.TextContent); ok {
			total += len(t.Text)
			textBlocks++
		}
	}
	if textBlocks == 0 || total <= budget {
		return content
	}

	// Over budget: gather all text (in order) and non-text blocks separately,
	// then emit the non-text blocks followed by one truncated text block.
	var sb strings.Builder
	out := make(agentcore.ContentList, 0, len(content))
	for _, c := range content {
		if t, ok := c.(agentcore.TextContent); ok {
			sb.WriteString(t.Text)
			continue
		}
		out = append(out, c)
	}
	out = append(out, agentcore.NewTextContent(truncateToBudget(sb.String(), budget)))
	return out
}

// truncateToBudget caps s at budget bytes. When s is longer it keeps a head and
// a tail preview (split evenly) joined by a "[truncated N bytes]" marker, so
// both the start and the end of the text survive. Cut points are pulled back to
// UTF-8 rune boundaries so no partial rune is emitted; N counts the raw bytes
// dropped from the middle. This is the single shared truncation idiom reused by
// both the bash tool's inner cap and the executor-layer budget.
func truncateToBudget(s string, budget int) string {
	if budget <= 0 || len(s) <= budget {
		return s
	}
	half := budget / 2
	head := trimUTF8Prefix(s[:half])
	tail := trimUTF8Suffix(s[len(s)-half:])
	removed := len(s) - len(head) - len(tail)
	return head + fmt.Sprintf("\n[truncated %d bytes]\n", removed) + tail
}

// trimUTF8Prefix drops trailing bytes of s that form an incomplete rune, so the
// returned prefix ends on a rune boundary.
func trimUTF8Prefix(s string) string {
	for len(s) > 0 {
		if r, size := utf8.DecodeLastRuneInString(s); r == utf8.RuneError && size <= 1 {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

// trimUTF8Suffix drops leading bytes of s that form an incomplete rune, so the
// returned suffix starts on a rune boundary.
func trimUTF8Suffix(s string) string {
	for len(s) > 0 {
		if r, size := utf8.DecodeRuneInString(s); r == utf8.RuneError && size <= 1 {
			s = s[1:]
			continue
		}
		break
	}
	return s
}

// decodeArgs unmarshals a tool's JSON arguments into T. On failure it returns an
// error result already shaped as "<tool>: invalid arguments: ...", so a tool's
// Execute can decode and bail in one line:
//
//	a, bad := decodeArgs[readToolArgs](args, "read")
//	if bad != nil {
//		return *bad, nil
//	}
//
// The ok flag distinguishes the failure case without comparing the zero value.
func decodeArgs[T any](args json.RawMessage, tool string) (T, *agentcore.AgentToolResult) {
	var a T
	if err := json.Unmarshal(args, &a); err != nil {
		res := errorResult(fmt.Sprintf("%s: invalid arguments: %v", tool, err))
		return a, &res
	}
	return a, nil
}

// errorToolResult builds an error ToolResultMessage directly (used when a call
// is aborted outside the normal finalize path).
func errorToolResult(call agentcore.AgentToolCall, msg string) agentcore.ToolResultMessage {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Content:    agentcore.ContentList{agentcore.NewTextContent(msg)},
		IsError:    true,
	}
}
