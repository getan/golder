package tui

import (
	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/contextbudget"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
)

// Options carries the resolved run configuration into Run. It deliberately
// mirrors repl.Options (see internal/cli/repl/interactive.go) field-for-field so
// cmd/golder's dispatch can map the same assembled environment to either path, and
// so downstream nodes can port the REPL's session/live/slash/trust wiring into
// the TUI without reshaping the entry seam. This skeleton node does not yet
// consume most fields — they are here to lock the contract.
type Options struct {
	Model        string
	ProviderName string
	Provider     provider.Provider
	BaseURL      string
	APIKey       string
	Protocol     string
	// Credentials is the shared resolver assembled by run.SetupEnv. APIKey is
	// retained as an embedding fallback for callers that do not use SetupEnv.
	Credentials *provider.CredentialStore
	// Version is the running build version (main.version), shown in the startup
	// banner. Empty or "dev"/"unknown" renders as-is with no update hint.
	Version string
	// NewSwarmBackend supplies session-scoped worker control without making the
	// terminal UI depend on the workspace implementation that embeds it.
	NewSwarmBackend func(string) manager.Backend
	// NoUpdateCheck disables automatic checks, not the explicit /update command.
	NoUpdateCheck bool
	// NoAnimations settles the logo immediately, disables status-bar motion,
	// and keeps the working indicator static (elapsed stats still refresh).
	// GOLDER_NO_ANIMATIONS and SSH detection also enable this in NewModel.
	NoAnimations bool
	// NoAltScreen forces inline rendering instead of the alternate screen.
	// Alt-screen remains the default, including over SSH, because its
	// differential repaint writes far fewer bytes to a latency-sensitive link.
	NoAltScreen bool
	// ForceAltScreen explicitly requests the alternate screen. It is retained
	// as a compatibility override; alt-screen is already the default.
	ForceAltScreen bool
	// ForceMouse is retained for compatibility; mouse tracking is now on by
	// default. Use NoMouse to opt out.
	ForceMouse bool
	// NoMouse disables mouse tracking. On a hard SSH disconnect the local
	// terminal can keep sending SGR mouse reports into the dead shell until the
	// terminal is reset; this is the explicit opt-out for that case.
	NoMouse bool
	// SSHCompat selects the SSH output compatibility layer: "", "off",
	// "coalesce", "noscroll", or "vt". Empty means coalesce over SSH and off
	// locally.
	SSHCompat string
	// ThinkingLevel is the resolved reasoning-effort level (US-023): it seeds the
	// live run config so every turn requests it, until a control command changes
	// it.
	ThinkingLevel  agentcore.ThinkingLevel
	Tools          []agentcore.AgentTool
	ToolPolicy     run.ToolPolicy
	EnableComputer bool
	SysPrompt      string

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
	// Skills is the pre-loaded skill set (loaded once by run.SetupEnv, shared with
	// prompt injection). Each is registered as a /skill-name command. Empty under
	// --no-skills, so nothing is registered.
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

	// Permissions is the live approval mode shared with the tool set (created
	// by run.SetupEnv and wired into every BashTool). The /permissions command
	// mutates it in place; a nil value falls back to a private auto state.
	Permissions *permissions.State
	// ReviewNotes is the announcement sink for mode decisions (approvals,
	// sandbox routing, denials, read-only blocks), shared with the gates.
	// The TUI routes notes into the run's event channel so they render as
	// transcript cards.
	ReviewNotes *run.ReviewNotes
	// Budget is the session-scoped context-window budget (created by
	// run.SetupEnv) shared by every run of the session, so the low-budget
	// reminder ladder and the context tools stay consistent across prompts.
	// A nil value falls back to a run-local state.
	Budget *contextbudget.State

	// MaxContext is the resolved [compaction] max_context value: a token count
	// or window fraction that lowers the auto-compaction trigger point. The
	// zero value leaves the defaults. It is read on every run, so a "N%" form
	// follows a /model switch that changes the window.
	MaxContext config.MaxContext

	// HistoryPath is the global prompt-history file (history.jsonl) the model
	// lazily reads for cross-session ↑/↓ browsing and appends every submission
	// to. Empty disables the feature entirely (tests construct models without
	// touching disk); cmd/golder resolves it under the golder home directory.
	HistoryPath string
}

func credentialsFor(opts Options) *provider.CredentialStore {
	if opts.Credentials != nil {
		return opts.Credentials
	}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(opts.ProviderName, opts.APIKey)
	return creds
}
