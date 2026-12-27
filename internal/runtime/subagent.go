// This file implements sub-agent orchestration (US-027, #45) with an optional
// process-isolation mode (US-019, #135).
//
// A sub-agent is a full agent loop with its own AgentContext (independent system
// prompt, message history and tool set), launched by the parent through a normal
// tool call. The child runs to completion and its final assistant text is fed
// back to the parent as the tool result - so from the parent loop's perspective
// a sub-agent is just another tool.
//
// Two isolation modes are supported, selected by SubAgentSpec.Isolation:
//
//   - Goroutine (default): the child loop runs in-process in a goroutine sharing
//     the parent process, matching the original "single-process goroutine" decision.
//   - Process: the parent spawns a fresh golder subprocess (golder --subagent-rpc)
//     and delegates the run over stdio JSON-RPC (reusing internal/jsonrpc). The
//     child runs in a separate process, so a crash or resource leak in the child
//     cannot affect the parent loop; a crash is surfaced as a tool error. The
//     subprocess resolves its own provider from the model/provider passed in the
//     request and inherits the parent environment for credentials.
//
// Because each Execute call spins up an independent run, multiple sub-agents can
// run concurrently (the batch executor already runs parallel tool calls in
// separate goroutines/processes).
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/hostcompat"
	"github.com/getan/golder/internal/jsonrpc"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/resourceguard"
)

// SubAgentIsolation selects how a sub-agent runs relative to its parent.
type SubAgentIsolation int

const (
	// SubAgentIsolationGoroutine runs the child agent loop in-process in a
	// goroutine. This is the default and the original behavior; it changes
	// nothing about how sub-agents previously ran.
	SubAgentIsolationGoroutine SubAgentIsolation = iota
	// SubAgentIsolationProcess runs the child in a fresh golder subprocess,
	// delegating the run over stdio JSON-RPC. A subprocess crash is surfaced to
	// the parent as a tool error and never affects the parent loop.
	SubAgentIsolationProcess
)

// SubAgentProcessConfig configures process-isolated sub-agent execution. It
// carries the serializable provider config the subprocess needs to reconstruct
// the run: the in-process Stream/GetAPIKey functions a goroutine-mode
// NewRunConfig returns cannot cross a process boundary, so the parent forwards
// the model (and optional base URL/protocol) and the subprocess resolves the
// provider itself, inheriting the parent environment for API keys.
type SubAgentProcessConfig struct {
	// Command is the executable to spawn. When empty, os.Executable() (the golder
	// binary itself) is used so a golder process spawns another golder.
	Command string
	// Args are appended to the command after the subagent-rpc flag. Rarely
	// needed; reserved for test doubles or non-standard layouts.
	Args []string
	// Model is the model id the subprocess runs against. Required. A
	// "provider/model" routed id (e.g. "openrouter/free") or an
	// ollama/nvidia-prefixed id resolves its own provider; a custom gateway
	// needs BaseURL/Protocol.
	Model string
	// BaseURL and Protocol override the provider endpoint and wire protocol for
	// custom gateways (Protocol "anthropic"/"openai" forces that wire format).
	// Empty falls back to the same resolution the CLI uses.
	BaseURL  string
	Protocol string
	// ToolNames restricts the subprocess's builtin tool set to the named tools
	// (e.g. a read-only researcher). Empty keeps all builtins. Non-builtin names
	// are ignored: custom/plugin tools cannot cross a process boundary, so a
	// process-isolated child runs with builtins only.
	ToolNames []string
	// Env is the child's environment (os/exec form). When nil the child inherits
	// the parent environment, which is how it picks up provider API keys.
	Env []string
	// Dir is the child's working directory; empty means the parent's.
	Dir string
	// Stderr optionally receives the child's stderr. When nil it is discarded.
	Stderr io.Writer
}

// SubAgentRunParams is the JSON-RPC request payload for a process-isolated
// sub-agent run (the "subagent/run" method). It is the wire contract between
// the parent (SubAgentTool in process mode) and the golder subprocess
// (cmd/golder --subagent-rpc).
type SubAgentRunParams struct {
	Prompt       string   `json:"prompt"`
	SystemPrompt string   `json:"systemPrompt,omitempty"`
	Model        string   `json:"model"`
	BaseURL      string   `json:"baseUrl,omitempty"`
	Protocol     string   `json:"protocol,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	// Auth is the dispatching session's authorization snapshot (see
	// agentcore.ToolAuth): the trust decision for the working directory, the
	// session reads grant, and the read and write roots the user allowed this
	// session. A subprocess cannot share the parent's gates - it is a different
	// address space - so it is handed the decisions those gates would have
	// applied and rebuilds equivalent gates around them. Omitted when the parent
	// ran with no gate chain, in which case the child's own gates fail closed on
	// anything they cannot settle.
	Auth *agentcore.ToolAuth `json:"auth,omitempty"`
	// Origin is the label the child stamps onto the questions and notes its
	// gates produce, so a line this process prints is attributable to the agent
	// that asked. It is the parent's own origin plus this child's name, and it
	// is never empty for a dispatched run.
	Origin string `json:"origin,omitempty"`
	// ResourceScope is descriptive correlation metadata, never authority.
	ResourceScope *resourceguard.Scope `json:"resourceScope,omitempty"`
}

// SubAgentRunResult is the JSON-RPC response payload carrying the child's final
// assistant text.
type SubAgentRunResult struct {
	Text string `json:"text"`
}

// SubAgentRPCMethod is the JSON-RPC method name the parent calls on the
// subprocess: "subagent/run".
const SubAgentRPCMethod = "subagent/run"

// SubAgentRPCFlag is the command-line flag the parent launches the golder
// subprocess with so it enters the sub-agent RPC server mode: "--subagent-rpc".
const SubAgentRPCFlag = "--subagent-rpc"

// SubAgentSpec declares a spawnable sub-agent: its identity (surfaced to the
// model as a tool), the system prompt and tools its child context runs with,
// and a factory for the child's run configuration (provider stream, batch
// registry, hooks). The factory is called once per spawn so each child gets an
// independent RunConfig; NewRunConfig must wire a ToolRegistry consistent with
// Tools. It is used by goroutine mode; process mode uses Process instead (the
// subprocess builds its own RunConfig from the serializable provider config).
type SubAgentSpec struct {
	// Name is the tool name the parent invokes to spawn this sub-agent.
	Name string
	// Description is injected into the parent's tool list / capability list so
	// the model knows when to delegate.
	Description string
	// SystemPrompt seeds the child context's system prompt. When empty the child
	// runs with no system prompt.
	SystemPrompt string
	// Tools is the child's independent tool set. It may differ from the parent's
	// (e.g. a read-only researcher sub-agent) and may be empty. In goroutine
	// mode these exact tools run in-process; in process mode only the tools'
	// NAMES are forwarded (the subprocess rebuilds builtins by name).
	Tools []agentcore.AgentTool
	// NewRunConfig builds the loop configuration for one child run in goroutine
	// mode. It is called per spawn; the returned config's Batch registry should
	// contain Tools. Ignored in process mode (the subprocess resolves its own).
	NewRunConfig func() RunConfig
	// Isolation selects goroutine (default) vs process execution. Zero value is
	// goroutine, preserving the original behavior.
	Isolation SubAgentIsolation
	// Process configures process-isolated execution. Required when Isolation is
	// SubAgentIsolationProcess; ignored otherwise.
	Process SubAgentProcessConfig
	// Schema, when non-empty, overrides the default single-prompt argument schema
	// advertised to the model. The generic task tool uses this to also accept an
	// optional description; a nil/empty Schema keeps the original prompt-only
	// schema so existing specs are unaffected.
	Schema json.RawMessage
	// Sem, when non-nil, is a shared buffered channel used as a concurrency
	// semaphore for goroutine-mode runs: executeGoroutine acquires a slot before
	// spawning the child and releases it when the child settles. A full channel
	// blocks (queues) the acquire rather than erroring. nil disables limiting, so
	// existing sub-agent specs run unbounded exactly as before.
	Sem chan struct{}
	// ProjectContext opts this sub-agent into the parent session's project
	// context: the parent system prompt (project instructions, environment,
	// skills) and a git-status brief. The generic task tool sets it; specialized
	// skill sub-agents keep their own focused system prompt.
	ProjectContext bool
	// ProjectDir is the working directory whose git status is added to the
	// project brief. Empty omits the git probe.
	ProjectDir string
}

const (
	// SubAgentContextFresh starts the child with only the delegated task (plus
	// project instructions) — the default, used for independent fan-out.
	SubAgentContextFresh = "fresh"
	// SubAgentContextFork inherits the parent conversation and system prompt,
	// used when the task continues work already discussed in the parent.
	SubAgentContextFork = "fork"
)

func normalizeSubAgentContext(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", SubAgentContextFresh:
		return SubAgentContextFresh, nil
	case SubAgentContextFork:
		return SubAgentContextFork, nil
	default:
		return "", fmt.Errorf("sub-agent context must be %q or %q, got %q", SubAgentContextFresh, SubAgentContextFork, mode)
	}
}

// subAgentArgs is the JSON argument shape for a sub-agent tool call: a
// free-form prompt describing the delegated task, plus an optional short
// description used for status display (accepted by the generic task tool;
// ignored by prompt-only specs).
type subAgentArgs struct {
	Prompt      string `json:"prompt"`
	Description string `json:"description,omitempty"`
	// Context is "fresh" (default) or "fork". It is only advertised by the
	// generic task schema; other sub-agent schemas leave it empty.
	Context string `json:"context,omitempty"`
}

// subAgentSchema is the JSON Schema validating a sub-agent invocation.
var subAgentSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "prompt": {
      "type": "string",
      "description": "The task for the sub-agent to perform, described in full since the sub-agent runs with a fresh context."
    }
  },
  "required": ["prompt"],
  "additionalProperties": false
}`)

// SubAgentTool adapts a SubAgentSpec into an AgentTool. Executing it spawns a
// child agent run (in a goroutine or a subprocess, per Isolation) and returns
// the child's final text.
type SubAgentTool struct {
	spec SubAgentSpec
	// processCall, when non-nil, overrides the default subprocess transport for
	// process-isolated mode. Tests inject a fake to exercise the process-mode
	// logic (params shaping, crash-as-error, result forwarding) without building
	// a real binary; production leaves it nil so Execute uses defaultProcessCall.
	processCall func(ctx context.Context, cfg SubAgentProcessConfig, params SubAgentRunParams) (string, error)
}

// NewSubAgentTool builds a sub-agent tool from a spec. In goroutine mode
// NewRunConfig is required (it supplies the provider stream that drives the
// child); in process mode Process.Model is required instead.
func NewSubAgentTool(spec SubAgentSpec) *SubAgentTool {
	return &SubAgentTool{spec: spec}
}

func (t *SubAgentTool) Name() string { return t.spec.Name }

func (t *SubAgentTool) Description() string { return t.spec.Description }

func (t *SubAgentTool) Schema() json.RawMessage {
	if len(t.spec.Schema) > 0 {
		return t.spec.Schema
	}
	return subAgentSchema
}

// ExecutionMode is parallel: independent sub-agents may run concurrently, since
// each spawns its own context and run (goroutine or process) with no shared
// mutable state.
func (t *SubAgentTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// Execute spawns the child agent run and blocks until it settles, then returns
// the child's final assistant text as the tool result. The parent's ctx governs
// the child, so cancelling the parent run cancels in-flight sub-agents (in
// goroutine mode via ctx; in process mode via ctx cancelling the JSON-RPC call
// and Close killing the child).
func (t *SubAgentTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	// Goroutine mode requires NewRunConfig (it supplies the in-process provider
	// stream). Process mode does not - the subprocess resolves its own provider
	// from Process.Model - so the check is guarded to goroutine mode. This
	// preserves the original precedence (nil NewRunConfig reported before an
	// empty prompt) for the unchanged goroutine path.
	if t.spec.Isolation != SubAgentIsolationProcess && t.spec.NewRunConfig == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: no run configuration", t.spec.Name)
	}
	var a subAgentArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: decode args: %w", t.spec.Name, err)
		}
	}
	if a.Prompt == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: empty prompt", t.spec.Name)
	}
	contextMode, err := normalizeSubAgentContext(a.Context)
	if err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: %w", t.spec.Name, err)
	}
	ctx = resourceguard.WithScope(ctx, resourceguard.NewScope(ctx, resourceguard.ScopeSubagent))

	if t.spec.Isolation == SubAgentIsolationProcess {
		if agenttool.ResourceAdmissionFromContext(ctx) != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("resourceguard: process-isolated subagent cannot inherit the current resource supervisor")
		}
		if contextMode == SubAgentContextFork {
			return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: context=fork is unavailable in process isolation", t.spec.Name)
		}
		// Process mode returns only the child's final text (the JSON-RPC protocol
		// does not stream partial updates), so onUpdate is intentionally not
		// forwarded here; a caller supplying a sink gets no deltas in this mode.
		return t.executeProcess(ctx, a.Prompt)
	}
	var childStop *agenttool.ResourceStopLatch
	if agenttool.ResourceAdmissionFromContext(ctx) != nil {
		childStop = &agenttool.ResourceStopLatch{}
		ctx = agenttool.WithResourceStopLatch(ctx, childStop)
	}
	return t.executeGoroutine(ctx, id, a.Prompt, a.Description, contextMode, childStop, onUpdate)
}

// executeGoroutine runs the child agent loop in-process and returns its final
// text. This is the default mode and the original sub-agent behavior.
//
// id is the parent tool call's id and description is the (optional) task
// description; both are threaded onto any SubAgentProgressEvent emitted for this
// run so a consumer can key status by the parent task call. When the parent loop
// injected a run-level progress emitter into ctx (WithProgressEmitter), the
// child's tool-execution / turn boundaries are translated into
// SubAgentProgressEvent and surfaced up the parent stream; when no emitter is
// present (e.g. the tool is called directly in a unit test) progress reporting is
// silently skipped.
func (t *SubAgentTool) executeGoroutine(ctx context.Context, id, prompt, description, contextMode string, childStop *agenttool.ResourceStopLatch, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	// Every question this child's gates put to the person is labeled with the
	// agent that asked. Stamped before the run starts so the label travels with
	// the child's whole turn, and appending rather than replacing, so a nested
	// dispatch reads as the chain that produced the question.
	ctx = agentcore.WithAgentOrigin(ctx, t.spec.Name)
	// Concurrency guard: when a shared semaphore is configured, acquire a slot
	// before spawning the child and release it via defer so a panic or error
	// still frees the slot. A full channel blocks (queues) the acquire; a
	// cancelled parent ctx abandons the wait instead of blocking forever.
	if t.spec.Sem != nil {
		select {
		case t.spec.Sem <- struct{}{}:
			defer func() { <-t.spec.Sem }()
		case <-ctx.Done():
			return agentcore.AgentToolResult{}, ctx.Err()
		}
	}
	runCfg := t.spec.NewRunConfig()
	if admission := agenttool.ResourceAdmissionFromContext(ctx); admission != nil {
		runCfg.Batch.ResourceAdmission = admission
	}
	if t.spec.ProjectContext && contextMode == SubAgentContextFork {
		inheritTaskRunConfig(ctx, &runCfg)
		runCfg.compactBeforeFirstTurn = true
	}
	// Inherit the dispatching session's gates: the tool executor published the
	// chain this call runs under (run.Gates.Install), so the child uses the very
	// same trust / workspace-boundary / permission gates instead of whatever its
	// own factory assembled. This is what makes "which gates a run has" one
	// decision: the task factory in run.go no longer needs to guess, and a
	// nested child inherits again the same way.
	//
	// The chain carries the driver's answer channels (see run.Gates.chain), so a
	// child's consent question reaches the person watching the batch — labeled
	// with this child's origin — instead of failing closed on a question they
	// would have answered. A run with no channels (headless, an embedder) still
	// fails closed, because there the channels are simply absent.
	if chain := agentcore.ToolGatesFromContext(ctx); chain != nil {
		tec := &runCfg.Batch.ToolExecutorConfig
		if chain.PrepareArguments != nil {
			tec.PrepareArguments = chain.PrepareArguments
		}
		if chain.BeforeToolCall != nil {
			tec.BeforeToolCall = chain.BeforeToolCall
		}
		if chain.AfterToolCall != nil {
			tec.AfterToolCall = chain.AfterToolCall
		}
		if chain.ContainedReReview != nil {
			tec.ContainedReReview = chain.ContainedReReview
		}
		tec.GateChain = chain
		if fn := agentcore.ElicitationFromContext(ctx); fn != nil {
			tec.Elicitation = fn
		}
		if chain.OnChildStop != nil {
			// The SubagentStop hook family rides the loop's natural-end seam,
			// chained onto whatever this factory installed (an earlier blocking
			// decision wins, the same precedence every other seam uses).
			childStop, prev := chain.OnChildStop, runCfg.OnStop
			runCfg.OnStop = func(ctx context.Context, agentCtx *agentcore.AgentContext) *StopDecision {
				if prev != nil {
					if dec := prev(ctx, agentCtx); dec != nil && dec.Block {
						return dec
					}
				}
				if block, guidance := childStop(ctx, agentCtx); block {
					return &StopDecision{Block: true, Guidance: guidance}
				}
				return nil
			}
		}
	}
	// Advertise the child's tools to the model. A spec may pin an explicit set
	// (spec.Tools); otherwise fall back to the run config's registry — the tools
	// the executor can actually run — so a factory that wires only the registry
	// (like the generic task tool) still tells the child what it can call.
	// Without this the model is handed an empty tool list, can only reply with
	// text, and a delegated task that needs tools comes back empty.
	tools := t.spec.Tools
	if len(tools) == 0 && runCfg.Batch.ToolExecutorConfig.Registry != nil {
		tools = runCfg.Batch.ToolExecutorConfig.Registry.List()
	}
	// A child may leave shell sessions running (bash commands handed back as
	// bash_ids). The parent cannot reach a child's session manager, so the child
	// kills them once its loop settles; without this they would leak until
	// process exit.
	defer stopOwnedSessions(tools)
	systemPrompt := t.spec.SystemPrompt
	messages := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(prompt)}},
	}
	if t.spec.ProjectContext {
		systemPrompt = taskChildSystemPrompt(ctx, t.spec.SystemPrompt, agentcore.SystemPromptSnapshotFromContext(ctx), t.spec.ProjectDir, contextMode)
		var err error
		messages, err = taskChildMessages(contextMode, agentcore.MessageSnapshotFromContext(ctx), prompt)
		if err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: %w", t.spec.Name, err)
		}
	}
	childCtx := &agentcore.AgentContext{
		SystemPrompt: systemPrompt,
		Messages:     messages,
		Tools:        tools,
	}

	stream := StartRun(ctx, childCtx, runCfg)
	// Drain events (DrainStream never returns early, so the producer goroutine is
	// never blocked on back-pressure); forward streamed child text as
	// tool-execution updates when a sink is set.
	var h StreamHandler
	if onUpdate != nil {
		h.OnText = func(delta string) {
			onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(delta)}})
		}
	}
	// Progress reporting: when the parent loop injected a run-level emitter into
	// ctx, translate the child's tool-execution / turn boundaries into
	// SubAgentProgressEvent and emit them up the parent stream. Reporting is at
	// activity granularity (per child tool start / turn boundary), NOT per text
	// delta, so event volume stays proportional to the child's tool calls. Usage
	// is collected even when no parent progress emitter is installed.
	var usage agentcore.TokenTotals
	parentEmit := agentcore.ProgressEmitterFromContext(ctx)
	chars := 0
	if parentEmit != nil {
		// chars accumulates the child's streamed text length so a coarse output
		// token estimate can ride along on each progress event (0 = unknown).
		if prev := h.OnText; prev != nil {
			h.OnText = func(delta string) {
				chars += len(delta)
				prev(delta)
			}
		} else {
			h.OnText = func(delta string) { chars += len(delta) }
		}
	}
	lastActivity := "Thinking"
	h.OnEvent = func(ev agentcore.AgentEvent) {
		act := activityOf(ev)
		usageChanged := false
		switch e := ev.(type) {
		case agentcore.MessageEndEvent:
			switch message := e.Message.(type) {
			case agentcore.AssistantMessage:
				usage.Record(message.Usage)
				usageChanged = true
			case *agentcore.AssistantMessage:
				if message != nil {
					usage.Record(message.Usage)
					usageChanged = true
				}
			}
		case agentcore.ContextUsageEvent:
			usage.ContextTokens, usage.ContextWindow = e.Tokens, e.Window
			usageChanged = true
		}
		if act != "" {
			lastActivity = act
		} else if !usageChanged {
			return
		}
		if parentEmit != nil {
			_ = parentEmit(ctx, agentcore.SubAgentProgressEvent{
				ToolCallID:  id,
				Description: description,
				Activity:    lastActivity,
				Tokens:      estimateTokens(chars),
				Usage:       usage,
			})
		}
	}
	final, err := DrainStream(ctx, stream, h)
	if childStop != nil && childStop.Code() != "" {
		details := childStop.Details()
		if details == nil {
			details = map[string]any{"code": childStop.Code()}
		}
		details["effect_unknown"] = true
		details["subagentUsage"] = usage
		text := fmt.Sprintf("sub-agent %q stopped: %s; effects may be partial; do not automatically retry", t.spec.Name, childStop.Code())
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}, Details: details, IsError: true}, nil
	}
	if err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: %w", t.spec.Name, err)
	}
	text := ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	if text == "" {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", t.spec.Name)
	}
	// Surface a failed child run as a tool error so the parent model gets a
	// signal the delegation failed (the tool executor marks the result
	// IsError). A child whose final turn stopped on error/aborted otherwise
	// looks like a successful delegation carrying error text.
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q failed (%s): %s", t.spec.Name, final.StopReason, text)
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}, Details: map[string]any{"subagentUsage": usage}}, nil
}

// taskChildSystemPrompt builds the system prompt for a task child.
//
// Both modes inherit the entire system prompt: it contains user-authored base
// instructions as well as the guide, environment and project rules. Do not
// recover those fields by slicing the rendered text at an Environment marker:
// that silently drops a custom --system-prompt (which can contain that marker
// itself). Fresh means no conversation history, not fewer user instructions.
func taskChildSystemPrompt(ctx context.Context, generic, parent, projectDir, contextMode string) string {
	if contextMode == SubAgentContextFork && strings.TrimSpace(parent) != "" {
		// The parent guide tells the main agent to delegate with task; a fork
		// cannot (the nesting guard removes that tool), so state the boundary
		// explicitly instead of leaving the model to discover it from an
		// "unknown tool" error.
		return parent + "\n\n# Sub-agent boundary\n\n" + generic +
			" This is a forked child: use the inherited conversation as background and perform only the delegated task."
	}
	out := generic
	if strings.TrimSpace(parent) != "" {
		out = parent + "\n\n# Sub-agent boundary\n\n" + generic +
			" This is a fresh child: no parent conversation was inherited."
	}
	if brief := gitStatusBrief(ctx, projectDir); brief != "" {
		out += "\n\n# Working tree\n\n" + brief
	}
	return out
}

// taskChildMessages builds the child conversation.
//
// fresh: only the delegated task; the child has no parent history.
// fork: the parent conversation plus the task. The parent's own task tool-call
// is removed because the child is that call: leaving it in would present an
// unanswered tool call to the provider, and its result does not exist yet. The
// delegated prompt is appended as a user turn, matching every forked-subagent
// implementation (Claude Code, LangChain Deep Agents).
func taskChildMessages(contextMode string, parent agentcore.MessageList, prompt string) (agentcore.MessageList, error) {
	delegated := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(prompt)},
	}
	if contextMode != SubAgentContextFork {
		return agentcore.MessageList{delegated}, nil
	}
	if len(parent) == 0 {
		return nil, fmt.Errorf("context=fork needs a parent conversation, but none was available")
	}
	answered := answeredToolCallIDs(parent)
	out := make(agentcore.MessageList, 0, len(parent)+1)
	for _, msg := range parent {
		if asst, ok := msg.(agentcore.AssistantMessage); ok {
			trimmed := stripUnansweredToolCalls(asst, answered)
			if trimmed == nil {
				continue
			}
			out = append(out, *trimmed)
			continue
		}
		out = append(out, msg)
	}
	out = append(out, delegated)
	return out, nil
}

// answeredToolCallIDs indexes the tool calls that already have a result in the
// parent snapshot. A forked child is dispatched from the middle of a turn, so
// every call in the spawning assistant message (its own and any sibling task
// calls in the same batch) is still unanswered; leaving one behind would hand
// the provider an assistant tool call with no matching tool result.
func answeredToolCallIDs(msgs agentcore.MessageList) map[string]struct{} {
	answered := make(map[string]struct{})
	for _, msg := range msgs {
		if tr, ok := msg.(agentcore.ToolResultMessage); ok && tr.ToolCallID != "" {
			answered[tr.ToolCallID] = struct{}{}
		}
	}
	return answered
}

// stripUnansweredToolCalls removes tool calls that have no result yet. It
// returns nil when the assistant message consisted only of those calls, so the
// child does not inherit an empty assistant turn.
func stripUnansweredToolCalls(msg agentcore.AssistantMessage, answered map[string]struct{}) *agentcore.AssistantMessage {
	filtered := make(agentcore.ContentList, 0, len(msg.Content))
	removed := false
	for _, block := range msg.Content {
		if call, ok := block.(agentcore.ToolCallContent); ok {
			if _, hasResult := answered[call.ID]; !hasResult {
				removed = true
				continue
			}
		}
		filtered = append(filtered, block)
	}
	if !removed {
		return &msg
	}
	if len(filtered) == 0 {
		return nil
	}
	msg.Content = filtered
	if len(msg.ToolCalls()) == 0 && msg.StopReason == agentcore.StopReasonToolUse {
		msg.StopReason = agentcore.StopReasonEndTurn
	}
	return &msg
}

// sessionStopper is implemented by tools that own OS processes which must not
// outlive the run (the bash tool's shell sessions).
type sessionStopper interface{ StopSessions() }

// stopOwnedSessions terminates any sessions owned by tools.
func stopOwnedSessions(tools []agentcore.AgentTool) {
	for _, t := range tools {
		if s, ok := t.(sessionStopper); ok {
			s.StopSessions()
		}
	}
}

// executeProcess runs the child agent loop in a fresh golder subprocess over stdio
// JSON-RPC and returns its final text. A subprocess crash, transport error, or
// failed child run is surfaced as a tool error; the parent loop is unaffected.
// Streamed child text is not forwarded (the process protocol returns only the
// final result); the parent sees the complete result when the child settles.
func (t *SubAgentTool) executeProcess(ctx context.Context, prompt string) (agentcore.AgentToolResult, error) {
	cfg := t.spec.Process
	if cfg.Model == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: process mode requires Process.Model", t.spec.Name)
	}
	// Forward the child's tool names so the subprocess can rebuild a matching
	// builtin set; an explicit ToolNames list wins over deriving from Tools.
	toolNames := cfg.ToolNames
	if len(toolNames) == 0 {
		for _, tl := range t.spec.Tools {
			toolNames = append(toolNames, tl.Name())
		}
	}
	params := SubAgentRunParams{
		Prompt:       prompt,
		SystemPrompt: t.spec.SystemPrompt,
		Model:        cfg.Model,
		BaseURL:      cfg.BaseURL,
		Protocol:     cfg.Protocol,
		Tools:        toolNames,
		// The label the child's notes carry, composed here so the separator and
		// the nesting rule stay in one place (see agentcore.WithAgentOrigin).
		Origin: agentcore.OriginFromContext(agentcore.WithAgentOrigin(ctx, t.spec.Name)),
	}
	if scope, ok := resourceguard.ScopeFromContext(ctx); ok {
		params.ResourceScope = &scope
	}
	// Carry the session's decisions across the boundary (see SubAgentRunParams.Auth):
	// the child rebuilds its gates from them, so a process-isolated sub-agent is
	// gated by what the user already answered instead of guessing.
	if chain := agentcore.ToolGatesFromContext(ctx); chain != nil && chain.Snapshot != nil {
		auth := chain.Snapshot()
		params.Auth = &auth
	}
	call := t.processCall
	if call == nil {
		call = defaultProcessCall
	}
	text, err := call(ctx, cfg, params)
	if err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q (process): %w", t.spec.Name, err)
	}
	if text == "" {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", t.spec.Name)
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}, nil
}

// subAgentEnv derives a spawned golder's environment from its parent's: the
// credential scrub of issue #568, plus the one exception that scrub gets wrong
// for a child that is the same agent in the same pane.
//
// Pane identity (hostcompat.IdentityEnv) says which multiplexer, socket, session
// and pane this process belongs to. Most of those names the scrub leaves alone
// anyway, but two of them it removes: the workspace marker, for its GOLDER_
// prefix, and the pane's own token, for the word in its name. A child without
// them believes it runs in no multiplexer at all — its states and its
// conversation would go nowhere, and a pane-side tool would stop recognising its
// own pane — so they are handed back through the allow list.
//
// The allow list is filtered to what the scrub would actually remove: re-
// injecting a name that survived would put the same variable in the child's
// environment twice. Nothing else is allowed through — no provider key, no API
// token, no other GOLDER_* setting — and the tool and read-only restrictions
// this child runs under are untouched, because they travel in the spec and the
// request rather than the environment.
func subAgentEnv(parent []string) []string {
	allow := hostcompat.IdentityEnv(parent)
	for name := range allow {
		if !provider.ScrubsCredentialVar(name) {
			delete(allow, name)
		}
	}
	return provider.ScrubEnv(parent, allow)
}

// defaultProcessCall is the production subprocess transport: it launches the
// golder binary (or cfg.Command) with the subagent-rpc flag, sends a single
// "subagent/run" JSON-RPC request over the child's stdin, and returns the
// child's final text from the response. The child is closed (killed if it does
// not exit on its own) before returning. A crash, transport error, or RPC error
// is returned as a Go error so executeProcess surfaces it as a tool error.
func defaultProcessCall(ctx context.Context, cfg SubAgentProcessConfig, params SubAgentRunParams) (string, error) {
	command := cfg.Command
	if command == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve golder executable: %w", err)
		}
		command = exe
	}
	args := append([]string{SubAgentRPCFlag}, cfg.Args...)
	// Credential hygiene (issue #568): when the caller does not build the child
	// environment explicitly, default to a scrubbed one — the child must not
	// inherit credential-shaped variables it did not ask for. A parent that
	// knows the child needs a specific key builds cfg.Env from
	// provider.ScrubEnv with an allow entry.
	env := cfg.Env
	if env == nil {
		env = subAgentEnv(os.Environ())
	}
	client, err := jsonrpc.NewClient(jsonrpc.Config{
		Command: command,
		Args:    args,
		Env:     env,
		Dir:     cfg.Dir,
		Stderr:  cfg.Stderr,
	})
	if err != nil {
		return "", err
	}
	defer client.Close()
	raw, err := client.Call(ctx, SubAgentRPCMethod, params)
	if err != nil {
		return "", err
	}
	var res SubAgentRunResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode sub-agent result: %w", err)
	}
	return res.Text, nil
}

// RunSubAgentOnce runs one sub-agent loop to completion and returns the child's
// final assistant text. It is the execution core shared by the process-isolated
// subprocess (cmd/golder --subagent-rpc): given a resolved RunConfig (provider
// stream, tool registry) and the prompt/system prompt, it builds a fresh child
// context and drains the run. A run whose final turn stopped on error/aborted
// is reported as an error so the subprocess surfaces failure (as an RPC error)
// rather than returning empty text. It does not stream partial updates: the
// process protocol returns only the final result.
func RunSubAgentOnce(ctx context.Context, systemPrompt, prompt string, tools []agentcore.AgentTool, runCfg RunConfig) (string, error) {
	childCtx := &agentcore.AgentContext{
		SystemPrompt: systemPrompt,
		Messages: agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(prompt)}},
		},
		Tools: tools,
	}
	stream := StartRun(ctx, childCtx, runCfg)
	final, err := DrainStream(ctx, stream, StreamHandler{})
	if err != nil {
		return "", err
	}
	text := ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		// When the loop synthesizes an error turn (e.g. a provider connection
		// failure) the diagnostic lands in ErrorMessage, not Content; fall back
		// to it so the subprocess surfaces the real cause rather than a bare
		// "error" stop reason.
		if text == "" && final.ErrorMessage != "" {
			text = final.ErrorMessage
		}
		if text == "" {
			text = string(final.StopReason)
		}
		return text, fmt.Errorf("sub-agent failed (%s): %s", final.StopReason, text)
	}
	return text, nil
}
