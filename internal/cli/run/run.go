// Package run holds the run-assembly layer (US-005, #362): the shared setup that
// both the interactive REPL and the headless driver need — resolving the
// provider, building the tool set rooted at the working directory, discovering
// skills and managed extension sources, and constructing the loop RunConfig. Pulling it out of
// cmd/golder lets the subpackages assemble a run through one exported API instead
// of duplicating the wiring.
package run

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/compaction"
	"github.com/getan/golder/internal/compactionlog"
	"github.com/getan/golder/internal/contextbudget"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/hooks"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/memory"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/toolworker"
	"github.com/getan/golder/internal/trust"
)

// Env is the environment every run shares: the working directory, the tool set
// rooted at it, the resolved provider, and the system prompt. It is assembled
// once (SetupEnv) and consumed by whichever driver runs.
type Env struct {
	Cwd          string
	Tools        []agentcore.AgentTool
	Provider     provider.Provider
	ProviderName string
	SysPrompt    string
	// Credentials is the one provider credential resolver shared by the driver,
	// model picker, reviewer and sub-agents. It carries no displayable value.
	Credentials *provider.CredentialStore

	// Skills is the discovered skill set (loaded once here, empty under
	// --no-skills). It is threaded into the REPL so each skill is registered as a
	// /skill-name command, and the model-invocable subset is already injected into
	// SysPrompt.
	Skills []*runtime.Skill

	// Prompt is the launch context the system prompt was built from. It is kept
	// so a RESUMED session can rebuild its prompt through the same path: our own
	// text (guide, environment, AGENTS.md, skills) comes from here, the session's
	// recorded user inputs from the session header (see cli.ResumeSystemPrompt).
	Prompt runtime.PromptInputs

	// Extensions owns managed CLI/MCP/legacy sources. Discovery never starts
	// third-party code. The caller closes it when the session ends.
	Extensions *extensions.Manager

	// Memory is the persistent memory store opened once for the run (issue #481),
	// or nil when persistent memory is disabled (memory.enabled=false), tools are
	// disabled (--no-tools), or the store could not be opened (a non-fatal
	// failure). When non-nil the caller MUST Close it when the run ends. The store
	// is also handed to the memory_search tool (in Tools) and, through it, the
	// per-turn memory reminder provider, so this field exists mainly so the owner
	// can close the DB — downstream wiring reaches the store via the tool.
	Memory *memory.Store

	// Schedule is the session-local reminder scheduler (issue #565), or nil when
	// tools are disabled. Its schedule_* tools are already in Tools; the store is
	// surfaced so run assembly can wire due-reminder delivery into the loop's
	// GetFollowUpMessages seam (see NewConfig) and front-ends can reach it via
	// agenttool.ScheduleFromTools.
	Schedule *agenttool.Schedule

	// Permissions is the live approval mode shared by every gate and bash tool
	// assembled here. /permissions mutates it; a switch applies to the next
	// tool call, even mid-run.
	Permissions *permissions.State

	// ReviewNotes is the announcement sink for mode decisions (approvals,
	// sandbox routing, denials, read-only blocks). The parent gate and every
	// task-child gate publish here; the active driver registers a handler so
	// the notes reach its transcript.
	ReviewNotes *ReviewNotes

	// Budget is the session-scoped context-window budget shared by every run of
	// the session. Tools and the low-budget reminder read it through the run
	// context; keeping one object per session means the reminder ladder survives
	// across prompts instead of restarting at every run.
	Budget *contextbudget.State
}

// SetupEnv resolves the provider for model/baseURL, builds the tool set rooted
// at the working directory, and constructs the system prompt — the setup the
// REPL and headless drivers both need. systemPrompt, when non-empty, replaces
// the default base instruction (mirrors pi's --system-prompt); appendSystemPrompt
// entries are each resolved (a path to an existing file is read, otherwise the
// value is literal text) and layered onto the end of the prompt (mirrors pi's
// --append-system-prompt). apiKey is the resolved credential (CLI --api-key or
// config.toml) used as the override for sub-agent credential resolution so
// dispatched task children authenticate the same way the parent does. policy is
// the --allowed-tools/--disallowed-tools boundary; it is validated against the
// fully assembled tool set and then applied, so an unknown tool name is a usage
// error rather than a silently ineffective boundary. It returns an error rather
// than exiting so the caller owns exit-code mapping.
func SetupEnv(model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, setup ...SetupOptions) (Env, error) {
	start := time.Now()
	diagtrace.Event("setup", "begin")
	cwd, _ := os.Getwd()
	if len(setup) > 0 && strings.TrimSpace(setup[0].Cwd) != "" {
		candidate, err := filepath.Abs(strings.TrimSpace(setup[0].Cwd))
		if err != nil {
			return Env{}, fmt.Errorf("project directory: %w", err)
		}
		if resolved, resolveErr := filepath.EvalSymlinks(candidate); resolveErr == nil {
			candidate = resolved
		}
		info, err := os.Stat(candidate)
		if err != nil {
			return Env{}, fmt.Errorf("project directory: %w", err)
		}
		if !info.IsDir() {
			return Env{}, fmt.Errorf("project directory is not a directory: %s", candidate)
		}
		cwd = filepath.Clean(candidate)
	}
	step := time.Now()
	providerEnv := os.Getenv
	if len(setup) > 0 && setup[0].ProviderEnv != nil {
		providerEnv = setup[0].ProviderEnv
	}
	prov, resolvedName, err := provider.ResolveProvider(model, baseURL, protocol, providerName, providerEnv)
	if err != nil {
		return Env{}, err
	}
	credentials := provider.NewCredentialStore(nil)
	preloadNamed := true
	if len(setup) > 0 && setup[0].NoAmbientCredentials {
		credentials.DisableEnvironment()
		preloadNamed = false
	}
	if preloadNamed {
		if cfg, err := config.LoadFileConfig(config.FileConfigPath()); err == nil {
			launchcfg.ApplySavedNamedCredentials(credentials, cfg)
		}
	}
	namedLaunch := preloadNamed && len(setup) > 0 && setup[0].LaunchCredentialNamed &&
		credentials.Status(resolvedName).Named
	if apiKey != "" && !namedLaunch {
		credentials.SetOverride(resolvedName, apiKey)
	}
	diagtrace.Event("setup", "provider name=%s duration=%s", resolvedName, time.Since(step))
	step = time.Now()
	appends, err := resolveAppendInstructions(appendSystemPrompt)
	if err != nil {
		return Env{}, err
	}
	diagtrace.Event("setup", "append instructions count=%d duration=%s", len(appends), time.Since(step))
	// The approval mode is process-wide live state: tools and gates read it on
	// every call, so a /permissions switch applies immediately. The default is
	// auto; GOLDER_PERMISSIONS (or the legacy GOLDER_JUDGE=off) overrides, and the
	// CLI flag is applied by main after SetupEnv.
	permState := permissions.New(permissions.Auto)
	if m, ok := permissions.FromEnv(os.Getenv); ok {
		permState.Set(m)
	}
	notes := NewReviewNotes()
	budget := contextbudget.New()
	step = time.Now()
	tools := BuiltinTools(cwd, noTools)
	noTuios := len(setup) > 0 && setup[0].NoTuios
	if noTuios {
		tools = withoutTuiosTools(tools)
	}
	diagtrace.Event("setup", "tools built count=%d duration=%s", len(tools), time.Since(step))
	WirePermissionState(tools, permState)
	// Open the persistent memory store once (issue #481) and expose it as the
	// memory_search tool so the agent can recall earlier context. Memory is a
	// tool, so it is skipped under --no-tools; memory.enabled=false disables it
	// too. Opening is non-fatal: a failure logs and leaves memory off, matching
	// the "fall back to file-based auto-memory" contract.
	var memStore *memory.Store
	if !noTools {
		if dir := golderhome.File(golderhome.SessionsDir); dir != "" {
			tools = append(tools, &agenttool.SessionSearchTool{Dir: dir, ProjectDir: cwd})
		}
		step = time.Now()
		if store, err := OpenMemoryStore(memEnabled); err != nil {
			fmt.Fprintf(os.Stderr, "golder: memory disabled: %v\n", err)
		} else if store != nil {
			memStore = store
			projectID := memory.ProjectID(cwd)
			tools = append(tools, &agenttool.MemorySearchTool{
				Store:         store,
				DefaultScopes: memory.DefaultScopes(projectID, ""),
			})
			tools = append(tools, &agenttool.MemoryCoreTool{
				Root:      store.Root(),
				ProjectID: projectID,
			})
		}
		diagtrace.Event("setup", "memory enabled=%t duration=%s", memStore != nil, time.Since(step))
	}
	// Wire the generic task tool (US-002, #454) unless tools are disabled. It
	// dispatches general-purpose sub-agents that reuse the resolved provider
	// stream/model. Each spawn gets a fresh child RunConfig whose registry is the
	// builtins with "task" removed (the nesting guard, so a child cannot fan out
	// again), and all task calls in a run share one semaphore capping concurrency.
	if !noTools {
		sem := runtime.NewSubagentSemaphore()
		// The child resolves credentials the same way the parent does: env/OAuth via
		// a fresh store, plus the CLI/config api key as an override. Without the
		// override a child would get an empty key whenever auth comes from config.toml
		// or --api-key (not an env var), leaving every sub-agent unauthenticated.
		childCreds := credentials
		childClassifier := NewReviewer(model, resolvedName, prov, childCreds, "", cwd, Trusted(cwd))
		// Fallback gates for a child dispatched outside a session's chain. Every
		// CLI driver publishes its session chain onto the tool call's context
		// (Gates.Install), and the sub-agent tool replaces this fallback with it
		// wholesale — so a task child normally runs under the session's trust,
		// workspace and permission gates. The fallback exists for the embedder
		// that calls SetupEnv directly (the SDK) and never assembles a session
		// chain: without it those children would run with no gates at all, which
		// is strictly weaker than the behavior this refactor replaced.
		childGates := NewGates(GatesOpts{
			Cwd:        cwd,
			Perms:      permState,
			Sandboxed:  SandboxGate(),
			Classifier: func() judge.Classifier { return childClassifier },
			ExtraRoots: ReadableExtraRoots(),
		})
		factory := func() runtime.RunConfig {
			childTools := ChildToolSet(cwd, policy)
			if noTuios {
				childTools = withoutTuiosTools(childTools)
			}
			WirePermissionState(childTools, permState)
			cfg := runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{
					Model:     model,
					Provider:  resolvedName,
					Stream:    provider.StreamFnFromProvider(prov),
					Prewarm:   provider.PrewarmFunc(prov),
					GetAPIKey: childCreds.GetAPIKey,
				},
				Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{
					Registry: ToolRegistry(childTools),
				}},
			}
			childGates.Install(&cfg, nil, HookDeps{})
			return cfg
		}
		tools = append(tools, runtime.NewTaskToolWithOptions(factory, sem, runtime.WithTaskProjectDir(cwd)))
	}
	// Wire the session-local reminder scheduler (issue #565) unless tools are
	// disabled: three schedule_* tools over one in-memory store, whose due
	// reminders are delivered as follow-up user turns through the loop's
	// GetFollowUpMessages seam. The store is surfaced on Env so run assembly
	// (NewConfig) and front-ends (ScheduleFromTools) can wire delivery.
	var sched *agenttool.Schedule
	if !noTools {
		sched = agenttool.NewSchedule()
		tools = append(tools, agenttool.ScheduleTools(sched)...)
	}
	// Managed discovery is data-only, including legacy executables. In particular
	// it must not run code before the front-end's first workspace trust question.
	ignoreExtensions := len(setup) > 0 && setup[0].NoExtensions
	ext, err := extensions.New(extensions.Options{Cwd: cwd, NoTools: noTools, IgnoreSources: ignoreExtensions,
		Permissions: permState, Allow: policy.AllowsName})
	if err != nil {
		if memStore != nil {
			_ = memStore.Close()
		}
		return Env{}, err
	}
	setupOK := false
	defer func() {
		if !setupOK {
			_ = ext.Close()
			if memStore != nil {
				_ = memStore.Close()
			}
		}
	}()
	tools = append(tools, ext.Tools()...)
	// Enforce the --allowed-tools/--disallowed-tools boundary now that the set is
	// complete. Validation must happen here rather than at flag-parse time: plugin
	// and memory tool names only exist at runtime, so an earlier check would reject
	// legitimate names. Filtering here — at the registration layer, before the
	// BeforeToolCall confirmation gate — is what makes the boundary structural: a
	// removed tool is never advertised and never dispatchable, so --approve cannot
	// widen it.
	known := append(append([]agentcore.AgentTool{}, tools...), ext.KnownTools()...)
	if !noTools && len(tools) > 0 {
		known = append(known, &agenttool.ComputerTool{}, &agenttool.ComputerRequestTool{})
	}
	if err := ValidateToolPolicy(known, policy); err != nil {
		return Env{}, err
	}
	tools = ApplyToolPolicy(tools, policy)
	if len(tools) == 0 && !noTools && !policy.IsZero() {
		fmt.Fprintln(os.Stderr, "golder: warning: the tool policy removed every tool; the model will run without tools")
	}
	// --no-tools already disables everything, so a tool policy alongside it has
	// no effect — and because the set is empty, ValidateToolPolicy above skipped
	// name validation, meaning a typo here would otherwise pass unnoticed. Say so
	// rather than letting the user believe a boundary is in force.
	if noTools && !policy.IsZero() {
		fmt.Fprintln(os.Stderr, "golder: warning: --no-tools disables all tools; --allowed-tools/--disallowed-tools are ignored (and unvalidated)")
	}
	// Load skills once (shared between prompt injection and /skill-name
	// registration). A partial parse error still yields the skills that DID load,
	// so one malformed file is a non-fatal warning rather than a hard failure.
	step = time.Now()
	skills, err := LoadSkills(noSkills)
	if err != nil {
		fmt.Fprintf(os.Stderr, "golder: skills: %v\n", err)
	}
	ext.SetSkills(skills, noSkills)
	skills = ext.Skills()
	diagtrace.Event("setup", "skills count=%d failed=%t duration=%s", len(skills), err != nil, time.Since(step))
	// The model can only load a skill's body when the read tool is present, so
	// advertise skills in the prompt only then (mirrors pi's selectedTools check).
	prompt := runtime.PromptInputs{
		Base:       systemPrompt,
		Appends:    appends,
		WorkingDir: cwd,
		Skills:     skills,
		Tools:      tools,
	}
	step = time.Now()
	sysPrompt, err := prompt.Build()
	if err != nil {
		return Env{}, err
	}
	diagtrace.Event("setup", "prompt bytes=%d duration=%s", len(sysPrompt), time.Since(step))
	diagtrace.Event("setup", "end tools=%d duration=%s", len(tools), time.Since(start))
	setupOK = true
	return Env{
		Cwd:          cwd,
		Tools:        tools,
		Provider:     prov,
		ProviderName: resolvedName,
		SysPrompt:    sysPrompt,
		Credentials:  credentials,
		Prompt:       prompt,
		Skills:       skills,
		Extensions:   ext,
		Memory:       memStore,
		Schedule:     sched,
		Permissions:  permState,
		ReviewNotes:  notes,
		Budget:       budget,
	}, nil
}

// resolveAppendInstructions maps each --append-system-prompt value to the text
// to append. Following pi, a value that names an existing regular file is read
// and its contents are appended; any other value (a non-existent path, or a
// directory) is treated as literal text. Only a value that stats as a regular
// file but then fails to read (e.g. a permission error) is reported, so a
// genuinely broken file path is not silently appended verbatim.
func resolveAppendInstructions(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		info, statErr := os.Stat(v)
		if statErr == nil && !info.IsDir() {
			data, err := os.ReadFile(v)
			if err != nil {
				return nil, fmt.Errorf("read --append-system-prompt file %q: %w", v, err)
			}
			out = append(out, string(data))
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// BuiltinTools returns the default file/shell tool set rooted at cwd, or nil
// when tools are disabled. The todo tool is stateful: a single TodoStore is
// created here and held by the one TodoTool instance, so the task list persists
// across calls within a run (a later write replaces the plan).
func BuiltinTools(cwd string, disabled bool) []agentcore.AgentTool {
	if disabled {
		return nil
	}
	return append(ProjectFileTools(cwd, ReadableExtraRoots()), builtinSessionTools(cwd, false, false)...)
}

// ManagedSessionTools is the built-in set for every agent the manager control
// plane owns: the manager itself and each worker. Its shell is writable, exactly
// like an ordinary golder session, because these agents do first-line work —
// git, tests, builds — and a read-only shell made that impossible.
//
// Workers share the project tree. Their attempt-scoped write authorizations
// bound lifetime and scope, but do not serialize concurrent writers.
// taskOwned keeps the per-attempt pane lifecycle that workers rely on.
func ManagedSessionTools(cwd string, taskOwned bool) []agentcore.AgentTool {
	return builtinSessionTools(cwd, false, taskOwned)
}

func builtinSessionTools(cwd string, inspectOnly, taskOwned bool) []agentcore.AgentTool {
	// A single session manager is shared by bash and write_stdin so a command
	// launched by bash is visible to the poll/interrupt tool.
	sessions := execsess.NewManager()
	tools := []agentcore.AgentTool{
		&agenttool.BashTool{Dir: cwd, Sessions: sessions, InspectOnly: inspectOnly},
		&agenttool.WriteStdinTool{Sessions: sessions},
		&agenttool.TodoTool{Store: agenttool.NewTodoStore()},
		&agenttool.AskUserTool{},
		&agenttool.GetContextRemainingTool{},
		&agenttool.NewContextTool{},
		&agenttool.SwarmTool{},
		&agenttool.WebFetchTool{},
		&agenttool.WebSearchTool{},
	}
	if agenttool.TuiosAvailable() {
		tools = append(tools, agenttool.NewTuiosTool(cwd, true))
		tools = append(tools, agenttool.NewWorkspaceTool(cwd, true))
	}
	// Inside a tuios pane the browser tool is advertised even before one exists:
	// browser open (and workspace create) start kitty-browse in a pane, and the
	// schema grows to the control actions once the socket appears. Existing
	// workspace instances can also be discovered without an exported path.
	if agenttool.BrowserAvailable() || agenttool.BrowserWorkspaceAvailable(cwd) || agenttool.NativeBrowserLauncherAvailable() || (agenttool.TuiosAvailable() && agenttool.KittyBrowseAvailable()) {
		tools = append(tools, agenttool.NewBrowserTool(cwd, true))
	}
	control := agenttool.NewControlGuard(cwd)
	control.BrowserProxy = provider.BrowserProxyServer
	control.InspectOnly, control.TaskOwned = inspectOnly, taskOwned
	for _, tool := range tools {
		switch t := tool.(type) {
		case *agenttool.TuiosTool:
			t.Control = control
		case *agenttool.WorkspaceTool:
			t.Control = control
		case *agenttool.BrowserTool:
			t.Control = control
		}
	}
	WireBashSandbox(tools, cwd)
	return tools
}

// ProjectFileTools builds just the builtin file tools, without shell, network,
// or desktop capabilities. Callers supply any additional readable roots.
func ProjectFileTools(cwd string, extra []string) []agentcore.AgentTool {
	// A single recorder is shared by the apply_patch tool so /rewind can roll
	// back every mutation from a turn.
	snap := agenttool.NewFileSnapshotRecorder()
	mode := seatbelt.ModeFromEnv()
	var fileRunner seatbelt.CallRunner
	if mode != seatbelt.ModeOff {
		sandboxStart := time.Now()
		if runner := seatbelt.New(cwd); runner != nil {
			fileRunner = runner
		}
		// On Linux this includes the one-time bwrap namespace probe, which can
		// block for seconds on a host whose sandbox is unusable.
		diagtrace.Event("setup", "sandbox runner=%t duration=%s", fileRunner != nil, time.Since(sandboxStart))
	}
	isolated := func(t agentcore.AgentTool) agentcore.AgentTool {
		return &toolworker.Tool{Original: t, Root: cwd, ExtraRoots: extra, Snap: snap, Runner: fileRunner,
			RequireIsolation: mode != seatbelt.ModeOff && seatbelt.Supported()}
	}
	return []agentcore.AgentTool{
		isolated(&agenttool.ReadTool{Root: cwd, ExtraRoots: extra}),
		isolated(&agenttool.ViewImageTool{Root: cwd, ExtraRoots: extra}),
		// One editing tool for the whole write path: apply_patch carries
		// adds, updates, moves, and deletes in a single call, so the model
		// keeps one editing tool in context instead of choosing between
		// write and edit on every change.
		isolated(&agenttool.ApplyPatchTool{Root: cwd, ExtraRoots: extra, Snap: snap, WritableAt: WritableAt}),
		isolated(&agenttool.GrepTool{Root: cwd}),
		isolated(&agenttool.FindTool{Root: cwd}),
	}
}

// BuiltinToolsExcept returns the default builtin tool set (BuiltinTools) with
// any tool whose name matches one of the except names removed. It backs the
// nesting guard for the generic task tool: a child sub-agent's registry is built
// with "task" excluded so a child can never spawn further sub-agents, capping
// delegation depth at one. With no except names it is equivalent to BuiltinTools.
func BuiltinToolsExcept(cwd string, disabled bool, except ...string) []agentcore.AgentTool {
	all := BuiltinTools(cwd, disabled)
	if len(except) == 0 || len(all) == 0 {
		return all
	}
	skip := make(map[string]struct{}, len(except))
	for _, n := range except {
		skip[n] = struct{}{}
	}
	out := make([]agentcore.AgentTool, 0, len(all))
	for _, t := range all {
		if _, ok := skip[t.Name()]; ok {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ReadableExtraRoots returns trusted directories the file tools may reach beyond
// the workspace root. The skills directory is included so the model can load the
// absolute SKILL.md paths golder advertises in the system prompt, and author or
// update skills there (they otherwise resolve outside the workspace and are
// rejected). An empty skills dir is dropped, so this stays a no-op when the home
// directory cannot be resolved.
func ReadableExtraRoots() []string {
	if dir := SkillsDir(); dir != "" {
		return []string{dir}
	}
	return nil
}

// ToolRegistry builds a registry from the given tools (skipping any that fail to
// register, e.g. a bad schema, which should not happen for built-ins).
func ToolRegistry(tools []agentcore.AgentTool) *agenttool.ToolRegistry {
	reg := agenttool.NewToolRegistry()
	for _, t := range tools {
		if err := reg.Register(t); err != nil {
			fmt.Fprintf(os.Stderr, "golder: tool registration failed: %v\n", err)
		}
	}
	return reg
}

// TodoReminders builds the per-turn system-reminder registry for a tool set
// (US-002): it locates the stateful TodoTool and registers a TodoReminderProvider
// over its shared store, so the model is reminded of unfinished tasks each turn.
// For a bound session it also registers an opt-in selective memory reminder
// over the memory_search tool's store, and registers the
// stateless BudgetReminderProvider, which reads the run's budget state from the
// context and reminds once per low-budget threshold crossing. Returns nil when
// no provider applies (e.g. --no-tools), leaving injection disabled.
//
// The memory provider is wired with the [memory] recall policy: it ships
// disabled by default. Enabled recall gates the lookup by input identity,
// intent, scope and a durable budget before reconciling the index.
func TodoReminders(tools []agentcore.AgentTool) *runtime.ReminderRegistry {
	var providers []runtime.ReminderProvider
	mem := config.ResolveMemoryRecall()
	if len(tools) > 0 {
		providers = append(providers,
			&runtime.SearchRepeatReminderProvider{},
			&runtime.RepeatCallReminderProvider{},
			&runtime.BudgetReminderProvider{},
		)
	}
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.TodoTool:
			if tool.Store != nil {
				providers = append(providers, &runtime.TodoReminderProvider{Store: tool.Store})
			}
		case *agenttool.MemorySearchTool:
			if tool.Store != nil {
				sessionID := ""
				for _, ref := range tool.DefaultScopes {
					if ref.Scope == memory.ScopeSessions {
						sessionID = ref.ScopeID
						break
					}
				}
				if sessionID == "" {
					continue
				}
				providers = append(providers, &runtime.MemoryReminderProvider{
					Store:             tool.Store,
					SessionID:         sessionID,
					Scopes:            append([]memory.ScopeRef(nil), tool.DefaultScopes...),
					Disabled:          !mem.Recall,
					MinUnits:          mem.RecallMinUnits,
					MinOverlap:        mem.RecallMinOverlap,
					ReconcileInterval: mem.RecallReconcile,
				})
			}
		}
	}
	if len(providers) == 0 {
		return nil
	}
	return runtime.NewReminderRegistry(providers...)
}

// ConfigureMemoryScopes stamps the current project and session onto the
// memory_search tool after the session identity is known. The initial
// SetupEnv scope has global+project; this adds the session scope before the
// reminder registry is built.
func ConfigureMemoryScopes(tools []agentcore.AgentTool, projectDir, sessionID string) {
	projectID := ""
	if strings.TrimSpace(projectDir) != "" {
		projectID = memory.ProjectID(projectDir)
	}
	scopes := memory.DefaultScopes(projectID, sessionID)
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.MemorySearchTool:
			tool.DefaultScopes = scopes
		case *agenttool.SessionSearchTool:
			tool.ProjectDir = projectDir
			tool.CurrentSessionID = sessionID
		}
	}
}

// MemoryRootFromTools returns the persistent memory root the run's memory_search
// tool is backed by (its Store.Root()), or "" when persistent memory is not wired
// into this tool set (memory.enabled=false, --no-tools, or the store failed to
// open). It is the canonical source of the memory root for checkpoint persistence
// and context rebuild (<root>/sessions/<id>/checkpoint.md): callers resolve the
// root through the opened store rather than re-deriving it from the session store.
func MemoryRootFromTools(tools []agentcore.AgentTool) string {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store.Root()
		}
	}
	return ""
}

// MemoryStoreFromTools returns the persistent memory Store backing the run's
// memory_search tool, or nil when persistent memory is not wired into this tool
// set. It lets status commands (/memory) inspect the live store without
// re-opening the database.
func MemoryStoreFromTools(tools []agentcore.AgentTool) *memory.Store {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store
		}
	}
	return nil
}

// SnapshotRecorderFromTools returns the shared FileSnapshotRecorder backing the
// run's apply_patch tool, or nil when file tools are disabled (--no-tools). The
// REPL uses it to commit a per-turn restore point and to serve /rewind.
func SnapshotRecorderFromTools(tools []agentcore.AgentTool) *agenttool.FileSnapshotRecorder {
	for _, t := range tools {
		if tool, ok := t.(*agenttool.ApplyPatchTool); ok {
			if tool.Snap != nil {
				return tool.Snap
			}
		}
		if tool, ok := t.(*toolworker.Tool); ok && tool.Name() == "apply_patch" {
			return tool.Snap
		}
	}
	return nil
}

// ExecSessionsFromTools returns the shared shell-session manager backing the
// run's bash / write_stdin tools, or nil when the shell tool is disabled.
func ExecSessionsFromTools(tools []agentcore.AgentTool) *execsess.Manager {
	for _, t := range tools {
		if bt, ok := t.(*agenttool.BashTool); ok && bt.Sessions != nil {
			return bt.Sessions
		}
	}
	return nil
}

// KillShellSessions terminates every still-running shell session in tools. It
// is the driver-exit hook: without it a long-running command handed back as a
// bash_id would be orphaned when the process quits. No-op when the shell tool
// is disabled.
func KillShellSessions(tools []agentcore.AgentTool) {
	if m := ExecSessionsFromTools(tools); m != nil {
		m.KillAll()
	}
}

// MemoryDir returns the persistent memory root directory: memory/ under the
// golder state root (a single global store so cross-project "global" memories
// are searchable, mirroring the session store's location). It returns "" when
// the root cannot be resolved.
func MemoryDir() string { return golderhome.File(golderhome.MemoryDir) }

// OpenMemoryStore opens the persistent memory store under MemoryDir() (index DB
// at <root>/index.db). It returns (nil, nil) — not an error — when persistent
// memory is disabled (memEnabled=false) or the home dir is unresolvable, so the
// caller degrades to file-based auto-memory without treating the off state as a
// failure. A genuine open failure is returned as an error for the caller to log
// non-fatally.
func OpenMemoryStore(memEnabled bool) (*memory.Store, error) {
	if !memEnabled {
		return nil, nil
	}
	root := MemoryDir()
	if root == "" {
		return nil, nil
	}
	dbPath := filepath.Join(root, "index.db")
	return memory.Open(dbPath, root, "")
}

// SkillsDir returns the directory skills are loaded from. It defaults to
// ~/.agents/skills, overridable via GOLDER_SKILLS_DIR. An empty string is returned
// when the home directory cannot be resolved and no override is set.
func SkillsDir() string {
	if dir := os.Getenv("GOLDER_SKILLS_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}

// LoadSkills discovers skills from SkillsDir() once, for both prompt injection
// and /skill-name registration. Under --no-skills it is a no-op.
func LoadSkills(noSkills bool) ([]*runtime.Skill, error) {
	if noSkills {
		return nil, nil
	}
	dir := SkillsDir()
	if dir == "" {
		return nil, nil
	}
	return runtime.LoadSkillsDir(dir)
}

// ConfigDir returns the golder state root, which is where the global config
// layer lives. An empty string means the root cannot be resolved (the caller
// then treats the global layer as absent).
func ConfigDir() string { return golderhome.Dir() }

// ResolveThinkingLevel resolves the effective reasoning-effort level through the
// layered config chain (US-023): default < global < project < env < CLI flag.
// The global layer is config.json in the golder state root; the
// project layer is ./.golder/config.json in the working directory. A malformed
// layer file or an invalid resolved value is a hard error, surfaced to the
// caller for exit-code mapping. cliLevel is the raw --thinking-level flag ("" =
// unset, so lower layers show through).
func ResolveThinkingLevel(cliLevel string) (agentcore.ThinkingLevel, error) {
	def := runtime.DefaultConfigLayer()
	layers := []*runtime.ConfigLayer{&def}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return "", err
		}
		layers = append(layers, global)
	}
	project, err := runtime.LoadConfigLayer(filepath.Join(".golder", "config.json"))
	if err != nil {
		return "", err
	}
	layers = append(layers, project)

	env := runtime.EnvConfigLayer(os.Getenv)
	layers = append(layers, &env)

	if v := strings.TrimSpace(cliLevel); v != "" {
		cli := runtime.ConfigLayer{ThinkingLevel: &v}
		layers = append(layers, &cli)
	}

	cfg, err := runtime.ResolveConfig(layers...)
	if err != nil {
		return "", err
	}
	return cfg.ThinkingLevel, nil
}

// ResolveHookSet resolves the effective hook set through the same layered config
// chain as ResolveThinkingLevel (default < global < project < env), with one
// difference required by FR-14: the project layer (./.golder/config.json under
// cwd) is only merged when the directory is trusted. An untrusted directory
// therefore contributes no hooks, so a checked-out repo cannot run arbitrary
// commands until the user trusts it. A malformed layer file is a hard error,
// surfaced to the caller. The returned set is empty (len 0) when no layer
// defines hooks, which InstallHooks treats as "no hooks" (FR-18).
func ResolveHookSet(cwd string, trusted bool) (hooks.HookSet, error) {
	def := runtime.DefaultConfigLayer()
	layers := []*runtime.ConfigLayer{&def}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return nil, err
		}
		layers = append(layers, global)
	}
	if trusted {
		project, err := runtime.LoadConfigLayer(filepath.Join(cwd, ".golder", "config.json"))
		if err != nil {
			return nil, err
		}
		layers = append(layers, project)
	}
	env := runtime.EnvConfigLayer(os.Getenv)
	layers = append(layers, &env)

	cfg, err := runtime.ResolveConfig(layers...)
	if err != nil {
		return nil, err
	}
	return cfg.Hooks, nil
}

// Trusted reports whether cwd is a trusted directory per the shared trust store
// ($GOLDER_HOME/trust.json). It is the trust gate for the non-interactive drivers
// (headless / TUI / sub-agent) that have no live trust.Manager to consult, so
// ResolveHookSet can honor FR-14 uniformly. A missing or unreadable store is
// treated as untrusted (fail closed): a directory only runs project-layer hooks
// after the user has explicitly trusted it.
func Trusted(cwd string) bool {
	m, err := trust.NewManager(trust.DefaultPath())
	if err != nil || m == nil {
		return false
	}
	return m.IsTrusted(cwd)
}

// NewConfig builds the loop configuration shared by every driver: the provider
// stream, the dynamic API-key resolver, and the tool registry. It is the single
// definition of "how a run is wired", so the REPL (streamRun) and the headless
// driver cannot drift apart.
func NewConfig(model, providerName string, thinking agentcore.ThinkingLevel, prov provider.Provider, creds *provider.CredentialStore, reg *agenttool.ToolRegistry, reminders *runtime.ReminderRegistry, sched *agenttool.Schedule, budget *contextbudget.State) runtime.RunConfig {
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         model,
			Provider:      providerName,
			ThinkingLevel: thinking,
			Stream:        provider.StreamFnFromProvider(prov),
			Prewarm:       provider.PrewarmFunc(prov),
			GetAPIKey:     creds.GetAPIKey,
			// Auto-compaction is on by default here so a headless/SDK run
			// cannot silently outgrow its window: the caller still gates it by
			// setting ContextWindow (0 = unknown = compaction disabled), which
			// headless does from the models.dev catalog. Drivers that build
			// their own RunConfig (REPL, TUI) set the same defaults with the
			// session's max_context applied.
			Compaction: compaction.DefaultCompactionSettings,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg},
		},
		Reminders:     reminders,
		Budget:        budget,
		CompactionLog: compactionlog.Log,
		// A run that never touched a tool gets one bounded second chance before
		// it settles: several providers answer a multi-step request with a plan
		// and end_turn, before any todo list exists to consult (see
		// runtime.RunConfig.FirstTurnNudge).
		FirstTurnNudge: true,
	}
	// Due session-local reminders ride the follow-up seam (issue #565): when the
	// run is about to settle, the loop consults the scheduler and queues each due
	// reminder as a normal user turn. A nil scheduler leaves the seam unwired.
	if sched != nil {
		cfg.GetFollowUpMessages = sched.FollowUpMessages
	}
	return cfg
}
