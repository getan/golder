// This file wires the line-based REPL (US-003) and session persistence
// (US-024, #43) into the golder command. When invoked without a prompt on a
// terminal, golder starts the REPL loop (see repl.go); each run's messages are
// persisted to a local JSONL session so the conversation can be listed, resumed
// and replayed later.
package repl

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/getan/golder/internal/cli/config"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/headless"
	"github.com/getan/golder/internal/cli/prompts"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/contextbudget"
	"github.com/getan/golder/internal/dream"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/session"
	"github.com/getan/golder/internal/trust"
)

// sessionStore returns the session store for the interactive REPL. It is a thin
// alias for headless.SessionStore so the REPL and headless runs share one store
// rooted at ~/.golder/sessions (or GOLDER_HOME).
func sessionStore() (*session.Store, error) {
	return headless.SessionStore()
}

// Options carries the resolved run configuration plus optional
// resume state into Run.
type Options struct {
	Model        string
	ProviderName string
	Provider     provider.Provider
	BaseURL      string
	APIKey       string
	Protocol     string
	// Credentials is the shared resolver assembled by run.SetupEnv. APIKey is
	// retained for embedders that construct Options directly.
	Credentials *provider.CredentialStore
	// Version is the build-time version string ("dev" for source builds, a real
	// "vX.Y.Z" for released binaries). It feeds the cached latest-release check so
	// the REPL prints the same one-line upgrade hint as the TUI banner. Mirrors
	// tui.Options.Version; dev/unparseable values never show the hint.
	Version string
	// ThinkingLevel is the resolved reasoning-effort level (US-023): it seeds the
	// live run config so every REPL turn requests it, until a control command
	// changes it.
	ThinkingLevel agentcore.ThinkingLevel
	Tools         []agentcore.AgentTool
	SysPrompt     string

	// Prompt is the launch context SysPrompt was built from (user-authored base
	// and appends, working directory, skills, tools). A resumed session rebuilds
	// its prompt through it — see cli.ResumeSystemPrompt — so the guide and
	// environment come from THIS binary while the session's own user inputs are
	// preserved.
	Prompt runtime.PromptInputs

	// ResumeID, when non-empty, resumes an existing session: its messages seed
	// the context and replayed transcript. Otherwise a fresh session is created.
	ResumeID string

	// Approve, when true, grants the launch directory session trust before the
	// run so the first-launch trust prompt is skipped and side-effect tools run
	// without per-call confirmation (mirrors pi's --approve/-a).
	Approve bool
	// Skills is the pre-loaded skill set (loaded once by setupAgentEnv, shared
	// with prompt injection). Each is registered as a /skill-name command. Empty
	// under --no-skills, so nothing is registered.
	Skills []*runtime.Skill

	Extensions *extensions.Manager

	// ConfigPrompts holds prompt-template paths from the config.toml `prompts`
	// array (settings tier); each is a file or dir loaded non-recursively.
	ConfigPrompts []string
	// CliPrompts holds --prompt-template paths (CLI tier, repeatable).
	CliPrompts []string
	// NoPromptTemplates disables all prompt-template discovery (global, project,
	// settings, CLI); built-in slash commands are unaffected. Independent of
	// --no-skills.
	NoPromptTemplates bool

	// Dream is the resolved [dream] configuration (US-008). Run uses it to decide
	// whether to launch the startup background consolidation; a zero value
	// (Enabled false) disables the auto-trigger entirely.
	Dream dream.Config

	// Permissions is the live approval mode shared with the tool set (created
	// by run.SetupEnv). /permissions mutates it in place. Nil falls back to a
	// private auto state.
	Permissions *permissions.State
	// ReviewNotes is the announcement sink for mode decisions (approvals,
	// sandbox routing, denials), shared with the gates. The REPL registers a
	// handler that prints each note to the current output.
	ReviewNotes *run.ReviewNotes

	// Budget is the session-scoped context-window budget (created by
	// run.SetupEnv) shared by every run of the session, so the low-budget
	// reminder ladder and get_context_remaining stay consistent across prompts.
	// A nil value falls back to a run-local state.
	Budget *contextbudget.State

	// MaxContext is the resolved [compaction] max_context value: a token count
	// or window fraction that lowers the auto-compaction trigger point. The
	// zero value leaves the defaults.
	MaxContext config.MaxContext
}

// Run starts the line-based REPL over a persisted session. It keeps
// a single growing AgentContext across prompts (so turns share history) and
// saves the session's messages after each run completes (see runREPL/streamRun
// in repl.go).
func Run(opts Options) error {
	creds := opts.Credentials
	if creds == nil {
		creds = provider.NewCredentialStore(nil)
		creds.SetOverride(opts.ProviderName, opts.APIKey)
	}
	reg := run.ToolRegistry(opts.Tools)

	store, err := sessionStore()
	if err != nil {
		return err
	}

	// Resolve the launch directory once (golder does not cd during a session). It is
	// the trust key, the directory side-effect tools are gated against, and — new
	// for #526 — the value stamped onto a fresh SessionHeader.Cwd so the session is
	// attributed to a project and a later /dream pass can distill it under the
	// right scope (mirrors headless.headlessCwd). An unresolvable cwd yields ""
	// (the session stays unattributed) rather than aborting the session.
	cwd, cwdErr := os.Getwd()

	// Establish the session: resume an existing one or create a fresh header.
	now := time.Now().UTC()
	var (
		agentCtx *agentcore.AgentContext
		header   session.SessionHeader
		history  []agentcore.AgentMessage
		curLeaf  string // active leaf id on resume; "" for a fresh session
		writer   *session.WriterLock
	)
	if opts.ResumeID != "" {
		writer, err = store.AcquireWriter(opts.ResumeID, "REPL")
		if err != nil {
			return err
		}
		// Interactive resume always appends a fresh user message before running,
		// so a session that ended normally (trailing assistant reply) is resumable
		// here. Restore the model window and the visible transcript separately.
		h, entries, err := store.LoadEntriesStreaming(opts.ResumeID)
		if err != nil {
			writer.Release()
			return err
		}
		curLeaf = session.LatestLeaf(entries)
		path := session.PathToLeaf(entries, curLeaf)
		msgs := session.ContextMessages(path)
		header = h
		// The guide and environment are rebuilt from this binary; the session's
		// own --system-prompt/--append-system-prompt inputs are carried over.
		agentCtx = &agentcore.AgentContext{SystemPrompt: cli.ResumeSystemPrompt(h, opts.Prompt), Messages: msgs, Tools: opts.Tools}
		history = session.TranscriptMessages(path)
	} else {
		agentCtx = &agentcore.AgentContext{SystemPrompt: opts.SysPrompt, Tools: opts.Tools}
		header = session.SessionHeader{
			ID:           session.NewID(now),
			CreatedAt:    now,
			UpdatedAt:    now,
			Model:        opts.Model,
			Provider:     opts.ProviderName,
			SystemPrompt: opts.SysPrompt,
			// Record the user-authored inputs separately so a later resume can
			// rebuild the rest of the prompt from the binary of the day.
			BaseInstruction:    opts.Prompt.Base,
			AppendInstructions: opts.Prompt.Appends,
			Cwd:                cwd,
		}
		writer, err = store.AcquireWriter(header.ID, "REPL")
		if err != nil {
			return err
		}
	}
	writerHandedOff := false
	defer func() {
		if !writerHandedOff && writer != nil {
			writer.Release()
		}
	}()

	// live holds the run configuration that a control command (e.g. /model) may
	// mutate mid-session. streamRun reads it on each prompt so a model switch
	// takes effect on the next turn; header is updated so the switch is persisted
	// with the session.
	live := &cli.LiveConfig{
		Model:         opts.Model,
		ProviderName:  opts.ProviderName,
		Provider:      opts.Provider,
		BaseURL:       opts.BaseURL,
		Protocol:      opts.Protocol,
		ThinkingLevel: opts.ThinkingLevel,
		ContextWindow: cli.ResolveContextWindow(opts.ProviderName, opts.Model),
		MaxContext:    opts.MaxContext,
	}

	// Project trust (US-018, #134): load the persisted trust store for the
	// launch directory. A load failure (e.g. a corrupted trust.json) is
	// non-fatal: trust is disabled (mgr stays nil) and the REPL still runs -
	// the store is surfaced rather than silently overwritten. cwd is captured
	// once above since golder does not cd during a session; if it cannot be resolved
	// trust is disabled too, since an empty cwd would silently never match.
	mgr, mgrErr := trust.NewManager(trust.DefaultPath())
	if mgrErr != nil {
		fmt.Fprintf(os.Stderr, "golder: trust store unavailable, trust disabled: %v\n", mgrErr)
		mgr = nil
	}
	if cwdErr != nil && mgr != nil {
		fmt.Fprintf(os.Stderr, "golder: cannot resolve working directory, trust disabled: %v\n", cwdErr)
		mgr = nil
	}
	// in is the shared input reader for the main loop and the tool-call
	// confirmation prompt (see repl.go). Wrapping os.Stdin once here means both
	// read from the same buffer.
	reader := bufio.NewReaderSize(os.Stdin, replScanBufInit)

	// Wire slash-commands: built-ins (compile-time) plus any user templates under
	// ~/.golder/commands (mirrors the commands/*.md convention) plus skills under
	// ~/.agents/skills. A load error is non-fatal — the REPL still runs with the
	// built-ins. Instance built-ins that need live state (/model, /help) are
	// registered against `live`.
	slash, err := prompts.BuildSlashRegistry(live, creds, opts.Skills, prompts.PromptTemplateSources{
		Extensions:     opts.Extensions,
		Settings:       opts.ConfigPrompts,
		CLI:            opts.CliPrompts,
		Disable:        opts.NoPromptTemplates,
		ProjectDir:     filepath.Join(cwd, ".golder", "prompts"),
		ProjectTrusted: mgr != nil && mgr.IsTrusted(cwd),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "golder: slash-commands: %v\n", err)
	}
	trust.RegisterCommand(slash, mgr, cwd)
	// The approval mode is live state shared with the tool set; /permissions
	// mutates it in place and its output follows the conversation language.
	permState := opts.Permissions
	if permState == nil {
		permState = permissions.New(permissions.Auto)
	}
	reviewNotes := opts.ReviewNotes
	if reviewNotes == nil {
		reviewNotes = run.NewReviewNotes()
	}
	prompts.RegisterPermissionCommand(slash, permState, func() string {
		return judge.ConversationLanguage(agentCtx.Messages)
	})
	prompts.RegisterBoundaryCommand(slash, func() string {
		return judge.ConversationLanguage(agentCtx.Messages)
	})
	if err := agenttool.ConfigurePaneAgent(context.Background(), opts.Tools, header.ID); err != nil {
		fmt.Fprintf(os.Stderr, "golder: pane control registration unavailable: %v\n", err)
	}
	prompts.RegisterPaneCommand(slash, opts.Tools)
	defer agenttool.ClosePaneAgent(opts.Tools)

	// --approve grants the launch directory session trust up front (mirrors pi's
	// --approve/-a), so the first-launch prompt is skipped and side-effect tools
	// run without per-call confirmation. Otherwise, on the first launch in an
	// undecided directory, ask the user how much to trust it before any tool
	// runs. This happens before replay so the trust question is the first thing
	// the user sees, not their prior history.
	trust.EstablishTrust(os.Stdout, reader, mgr, cwd, opts.Approve)

	// Replay the resumed conversation so the user sees history before re-prompting.
	if len(history) > 0 {
		replayTranscript(os.Stdout, history)
	}

	// Startup background consolidation (US-008, FR-4/FR-17): if dream is enabled
	// and due, spawn `golder --dream` in a goroutine now so it runs while the user
	// works — it never blocks the first prompt, and prints a one-line notice on
	// completion. The dream state/lock live under dream.ResolveMemoryRoot (the
	// same root the subprocess consolidates), independent of whether the memory
	// tool is wired into this session. Not-due / disabled is a cheap no-op.
	maybeStartBackgroundDream(os.Stdout, dream.ResolveMemoryRoot(), cwd, opts.Dream)

	writerHandedOff = true
	run.ConfigureMemoryScopes(opts.Tools, cwd, header.ID)
	return runREPL(os.Stdin, os.Stdout, replDeps{
		store:      store,
		writer:     writer,
		header:     header,
		agentCtx:   agentCtx,
		live:       live,
		reg:        reg,
		reminders:  run.TodoReminders(opts.Tools),
		schedule:   agenttool.ScheduleFromTools(opts.Tools),
		slash:      slash,
		creds:      creds,
		version:    opts.Version,
		trust:      mgr,
		cwd:        cwd,
		prompt:     opts.Prompt,
		in:         reader,
		confirmMu:  &sync.Mutex{},
		curLeaf:    curLeaf,
		persisted:  len(agentCtx.Messages),
		memoryRoot: run.MemoryRootFromTools(opts.Tools),
		memstore:   run.MemoryStoreFromTools(opts.Tools),
		snap:       run.SnapshotRecorderFromTools(opts.Tools),
		sessions:   run.ExecSessionsFromTools(opts.Tools),
		extensions: opts.Extensions,
		goal:       agenttool.NewGoalState(),
		telemetry:  cli.NewTelemetryHolder(),
		perms:      permState,
		notes:      reviewNotes,
		budget:     opts.Budget,
		// Reporting to the terminal multiplexer around this pane, when there is
		// one: the person's rail shows golder beside the other agents, and the
		// host gets the conversation id it needs to reopen this session. Nil
		// outside such a pane, and nil is a working no-op.
		host: hostReporter(os.Stderr),
	})
}
