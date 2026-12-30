// Command golder is the CLI entry point for the golder agent. It parses flags,
// overlays config.toml, and dispatches to one of the run modes — interactive
// REPL, headless print, session listing, or the internal sub-agent RPC server:
//
//	golder                                          # interactive REPL (on a TTY)
//	golder -p "read README and summarize"           # print mode: final text
//	golder -p "..." --output-format stream-json      # line-delimited JSON events
//	golder session export|list|resume <id>           # session sharing
//	golder update                                    # binary self-update
//
// The provider is resolved from --model against the built-in OpenAI-compatible
// gateways (OpenRouter by default, Ollama for local models), with the API key
// taken from the environment. The process exit code reflects success (0) or
// failure (1), so the command composes cleanly in pipelines. All run-assembly,
// REPL, headless, and config logic lives under internal/cli/*; this file keeps
// only flag parsing (cliOptions), config overlay (applyFileConfig), and the
// dispatch seam that wires those subpackages together.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/extensioncmd"
	"github.com/getan/golder/internal/cli/headless"
	"github.com/getan/golder/internal/cli/hostcmd"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/managerworker"
	"github.com/getan/golder/internal/cli/repl"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/cli/sessioncmd"
	"github.com/getan/golder/internal/cli/tui"
	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/dream"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/heapdiag"
	"github.com/getan/golder/internal/history"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/manager/workspacebackend"
	"github.com/getan/golder/internal/permissionruntime"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/proc"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/selfupdate"
	"github.com/getan/golder/internal/toolworker"
	"github.com/getan/golder/internal/webhook"
)

// Build metadata, injected at release time via -ldflags by goreleaser
// (see .goreleaser.yaml). They keep their default values for `go build`/
// `go run` from source, so `golder --version` still works without a release build.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// cliOptions is the parsed command line, produced by main() and consumed by
// dispatch. Separating parse from dispatch makes the dispatch logic testable
// without touching the global flag set.
type cliOptions struct {
	prompt        string
	printProvided bool
	model         string
	baseURL       string
	apiKey        string
	protocol      string
	// provider, when non-empty, selects a built-in provider by name from the
	// registry (mirrors pi's provider selection): provider.ResolveProvider then builds the
	// matching wire driver using the provider's default base URL, protocol, and
	// API-key env var, ignoring the model-id heuristics.
	provider      string
	outputFmt     string
	noTools       bool
	listSessions  bool
	noUpdateCheck bool
	// GitHub review webhook mode (--github-review, issue #567): run an isolated
	// webhook listener that turns PR ready-for-review events into read-only
	// review sessions.
	githubReview           bool
	githubWebhookSecretEnv string
	githubWebhookAddr      string
	githubWebhookRepo      string
	resumeID               string
	continueLast           bool
	// approve grants the launch directory session-level trust up front (mirrors pi's
	// --approve/-a): the first-launch trust prompt is skipped and side-effect
	// tools (bash/write/edit) run without per-call confirmation for this run.
	approve bool
	// noSkills disables skill discovery (mirrors pi's --no-skills): skills under
	// ~/.agents/skills are not loaded as /skill-name commands.
	noSkills bool
	// systemPrompt, when non-empty, replaces the default coding-assistant base
	// instruction (mirrors pi's --system-prompt). The environment block and
	// AGENTS.md injection still apply on top of it.
	systemPrompt string
	// appendSystemPrompt holds --append-system-prompt values (mirrors pi, repeatable):
	// each is a path to a file whose contents are appended, or literal text when
	// it is not an existing file. Appended after the base prompt and AGENTS.md.
	appendSystemPrompt []string
	// configPrompts holds prompt-template paths from the config.toml `prompts`
	// array (settings tier); each is a file or directory loaded non-recursively.
	// Populated by applyFileConfig; empty when the config omits `prompts`.
	configPrompts []string
	// promptTemplates holds --prompt-template paths (CLI tier, repeatable); each
	// is a file or directory loaded non-recursively.
	promptTemplates []string
	// noPromptTemplates disables all prompt-template discovery (global, project,
	// settings, CLI); built-in slash commands are unaffected. Independent of
	// --no-skills.
	noPromptTemplates bool
	// subagentRPC selects the process-isolated sub-agent server mode (US-019,
	// #135): golder reads JSON-RPC sub-agent run requests from stdin and writes
	// results to stdout. Internal, used by SubAgentTool's process mode.
	subagentRPC bool
	// dream, when set, runs the process-isolated memory-consolidation pass and
	// exits: golder enumerates + consolidates the global/project memory scope, emits
	// a single-line Report JSON on stdout, and exits 0/1. Internal, spawned by the
	// dream scheduler (and usable headlessly by scripts). See internal/dream and
	// SPEC §4.1/§4.2.
	dream bool
	// dreamDryRun pairs with --dream: analyze and report without writing files or
	// updating dream state (the lock is still taken). SPEC §5.5 dry-run row.
	dreamDryRun bool
	// thinkingLevel, when non-empty, is the --thinking-level flag: the reasoning
	// effort for requests (off|minimal|low|medium|high|xhigh|max). It is the highest-
	// precedence layer in ResolveThinkingLevel, overriding GOLDER_THINKING_LEVEL,
	// the config files, and the built-in default (max). The flag defaults to ""
	// so those lower layers can show through; a non-empty default would shadow
	// every one of them.
	thinkingLevel string
	// showVersion prints build metadata (version/commit/date, injected at release
	// time by goreleaser) and exits, without running the agent.
	showVersion bool
	// credentialRef is the config.toml `credential` value (issue #568): a named
	// reference into ~/.golder/.credentials.yaml (0600). It resolves to opts.apiKey
	// when no --api-key / config api_key is present; the literal secret never
	// touches config files.
	credentialRef string
	// resolvedCredential carries a named or explicit launch credential without
	// copying it into another string field. The wrapper also retains only safe
	// source metadata for GUI/status consumers.
	resolvedCredential launchcfg.CredentialResult
	// noTUI forces the line-based REPL instead of the full-screen TUI (US-001).
	// When set — or when stdout is not a TTY — the no-prompt path falls back to
	// repl.Run rather than launching tui.Run.
	noTUI bool
	// noAnimations disables cosmetic motion in the ordinary agent TUI.
	noAnimations bool
	// noAltScreen forces inline rendering instead of the alternate screen.
	noAltScreen bool
	// forceAltScreen explicitly requests the alternate screen; retained for
	// compatibility because alt-screen is already the default.
	forceAltScreen bool
	// mouse is retained as a compatibility no-op; mouse tracking is on by
	// default.
	mouse bool
	// noMouse disables mouse tracking.
	noMouse bool
	// sshCompat selects the SSH output compatibility layer.
	sshCompat string
	// debug enables diagnostic renderings that are hidden by default (currently
	// allow verdicts). It sets GOLDER_DEBUG for the render layers, so the same
	// switch also works for scripts that cannot pass a flag.
	debug bool
	// cwd, when non-empty, is the working directory golder switches to before doing
	// anything else (matches the Claude Agent SDK's cwd option / git -C). Every
	// cwd-derived resolution — built-in tool file roots, project trust, hooks
	// project dir, .golder/ project config, git info, the status-bar path — reads
	// os.Getwd(), so a single os.Chdir here makes all of them operate in the
	// given directory. This is what makes golder usable as an SDK backend that can
	// be pointed at an arbitrary project root.
	cwd string
	// memory holds the resolved [memory]/[checkpoint]/[compaction] config tables
	// (defaults applied, string forms parsed). These have no CLI flags — the
	// config file is their only source — so applyFileConfig always populates this
	// (defaults when the tables are absent) for downstream memory/checkpoint/
	// compaction wiring to consume. See config.MemorySettings.
	memory config.MemorySettings
	// dreamCfg is the resolved [dream] configuration (enabled / interval /
	// recent-sessions), populated by applyFileConfig from the [dream] table with
	// defaults applied. The interactive REPL consumes it to decide the startup
	// background auto-consolidation (US-008). Like memory it has no CLI flags.
	dreamCfg dream.Config
	// redactCfg is the [redact] table: the embedded DLP layer. It has no CLI
	// flags; applyFileConfig populates it and configureRedact installs the
	// process redactor before any run starts.
	redactCfg config.RedactConfig
	// allowedTools and disallowedTools are the --allowed-tools/--disallowed-tools
	// values: the tool-level admission boundary for the run, filling the gap
	// between "all tools" and --no-tools. Each is repeatable and each value may be
	// comma-separated. Names match case-insensitively, and deny wins over allow
	// when a name appears on both sides (fail-closed). The boundary is enforced at
	// the tool-registration layer in run.SetupEnv, strictly before the
	// BeforeToolCall confirmation gate, so --approve waives confirmation prompts
	// but can never widen the boundary.
	allowedTools    []string
	disallowedTools []string
	// permissions is the --permissions value: the approval mode for this
	// invocation (read-only|ask|auto|full-access). Empty leaves the mode
	// resolved from GOLDER_PERMISSIONS (default auto).
	permissions string
}

// providerToken is the launch credential after named-reference resolution. The
// value is passed directly to provider wiring and is never formatted or stored.
func (o cliOptions) providerToken() string {
	if value := o.resolvedCredential.ResolvedValue(); value != "" {
		return value
	}
	return o.apiKey
}

// credentialIsNamed reports whether providerToken came from a saved named
// credential reference, so SetupEnv can keep the source visible in listings.
func (o cliOptions) credentialIsNamed() bool {
	return o.resolvedCredential.Status.Source == launchcfg.CredentialNamed
}

func main() {
	provider.SetGolderClientVersion(version)
	if len(os.Args) > 1 && os.Args[1] == browserpool.HelperFlag {
		proc.Rename(proc.RoleBrowserHub)
		if err := browserpool.RunHelper(context.Background(), os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exit(1)
		}
		return
	}
	// The daemon has allocated this child's PTY, but no user program has run.
	// Bind only that device before entering Seatbelt, without reading config,
	// credentials, authorization state, or startup trace destinations.
	if len(os.Args) > 1 && os.Args[1] == seatbelt.TerminalBootstrapFlag {
		if err := seatbelt.ExecTerminalSandbox(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "golder: terminal sandbox:", err)
			exit(1)
		}
		return
	}
	// The hidden long-running modes are launched as plain `golder` children.
	// Renaming here, before config, credentials or flags are read, means the
	// re-exec repeats only cheap start-up work and the process appears under its
	// role for its whole life.
	if role := processRole(os.Args[1:]); role != "" {
		proc.Rename(role)
	}
	if executable, err := os.Executable(); err == nil {
		_ = seatbelt.ConfigureTerminalLauncher(executable)
	}
	// Start the one diagnostic clock before any startup work (config,
	// credentials, extensions, sandbox probes). Without GOLDER_TUI_TRACE or the
	// GOLDER_STARTUP_TRACE alias, every diagtrace call is a no-op.
	if err := diagtrace.InitFromEnv(); err != nil {
		fmt.Fprintf(os.Stderr, "golder: trace disabled: %v\n", err)
	}
	diagtrace.Event("main", "begin args=%d", len(os.Args))
	// Run a one-call file tool in the sandbox before reading config, credentials,
	// grants.json or CLI flags. The request and its authorization snapshot arrive
	// over stdin from the parent, which already ran the three gates.
	if len(os.Args) > 1 && os.Args[1] == toolworker.Flag {
		diagtrace.Event("main", "mode toolworker")
		if err := toolworker.Serve(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "golder: tool worker:", err)
			exitToolWorker(1)
		}
		exitToolWorker(0)
		return
	}
	// Resource admission is disabled by default while session-local isolation is
	// implemented. Keep the guardian helper flag available for explicit testing
	// and marker inspection, but do not connect or start it for normal runs.
	if _, err := heapdiag.StartFromEnv(os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "golder: heap profiling disabled: %v\n", err)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "extensions", "plugin", "mcp":
			exit(extensioncmd.RunVersion(os.Args[1], version, os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
			return
		case "workspace":
			proc.Rename(proc.RoleWorkspace)
			diagtrace.Event("main", "mode workspace")
			exit(runWorkspace(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "swarm-worker":
			proc.Rename(proc.RoleWorker)
			diagtrace.Event("main", "mode swarm-worker")
			exit(managerworker.Run(context.Background(), os.Args[2:], os.Stderr))
		case "browse":
			// Internal pane entry point, launched by the browser tool's
			// open action. It is intentionally not advertised in usage:
			// people and agents should use the browser tool, which owns the
			// pane identity, socket selection and cleanup.
			proc.Rename(proc.RoleBrowse)
			diagtrace.Event("main", "mode browse")
			exit(runBrowse(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "computer-pane":
			// Internal operator-only helper; the TUI owns its session and socket.
			proc.Rename(proc.RoleComputer)
			exit(runComputerPane(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
	}
	// Only this entry point promises that the executable implements `browse`.
	// Library/test callers keep the external-browser compatibility path unless
	// they explicitly configure the capability themselves.
	if executable, err := os.Executable(); err == nil {
		_ = agenttool.ConfigureEmbeddedBrowser(executable)
	}
	// Session subcommands (golder session export|list, issue #570) dispatch early
	// `golder session resume <id>` is sugar for `--resume <id>`: capture the id
	// and drop both words from argv so flag parsing sees a normal invocation;
	// the id feeds the resumeID resolution below. A bare `session resume`
	// without an id is a usage error.
	sessionResumeID := peelSessionResumeID(&os.Args)
	// like the other early-dispatch subcommands (host-compat, update, dream):
	// they are standalone actions that never touch the interactive/headless flag
	// surface.
	if len(os.Args) > 1 && os.Args[1] == "session" {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: golder session export|list|repair|resume|search [args]")
			exit(2)
		}
		diagtrace.Event("main", "mode session")
		exit(sessioncmd.Run(os.Args[2], os.Args[3:], os.Stdout, os.Stderr))
	}

	// `golder host-compat` reports what the terminal multiplexer around this
	// process sees (tuios or herdr) and installs the one file tuios needs to
	// recognise a golder pane. Like `session`, it is a standalone action that
	// never touches the interactive/headless flag surface, and it is
	// deliberately usable outside a multiplexer: that is where a person checks
	// why nothing shows up on the rail.
	if len(os.Args) > 1 && os.Args[1] == "host-compat" {
		diagtrace.Event("main", "mode host-compat")
		hostcmd.Version = version
		var sub string
		if len(os.Args) > 2 {
			sub = os.Args[2]
		}
		rest := []string{}
		if len(os.Args) > 3 {
			rest = os.Args[3:]
		}
		exit(hostcmd.Run(sub, rest, os.Stdout, os.Stderr))
	}

	// `golder update` is binary self-update (#466: download the latest release
	// and replace this binary). It is positional and distinct from the
	// flag-driven agent modes, so peel it off before pflag parsing.
	if len(os.Args) > 1 && os.Args[1] == "update" {
		diagtrace.Event("main", "mode update")
		exit(selfupdate.Run(context.Background(), version, os.Stdout, os.Stderr))
	}

	var opts cliOptions
	flag.StringVarP(&opts.prompt, "print", "p", "", "prompt to run in headless print mode")
	flag.StringVarP(&opts.model, "model", "m", launchcfg.DefaultModel, "model id to run against (a well-known model name like claude-opus-4-8 or deepseek-chat auto-selects its provider when --provider/--protocol/--base-url are unset)")
	flag.StringVarP(&opts.baseURL, "base-url", "u", "", "override provider base URL (e.g. local Ollama)")
	flag.StringVarP(&opts.apiKey, "api-key", "k", "", "API key for the resolved provider (overrides env/config; else <PROVIDER>_API_KEY)")
	flag.StringVarP(&opts.protocol, "protocol", "P", "", "force wire protocol for a custom endpoint: openai | anthropic (default: inferred from model id)")
	flag.StringVar(&opts.provider, "provider", launchcfg.DefaultProvider, "select a built-in provider by name (e.g. deepseek, minimax); uses its default base URL, protocol, and API-key env var (see --help provider list)")
	flag.BoolVar(&opts.githubReview, "github-review", false, "run the isolated GitHub ready-for-review webhook (issue #567): PR draft→ready creates a read-only review session and runs it")
	flag.StringVar(&opts.githubWebhookSecretEnv, "github-webhook-secret-env", "GOLDER_GITHUB_WEBHOOK_SECRET", "name of the env var holding the high-entropy GitHub webhook secret (credential reference; never the secret itself)")
	flag.StringVar(&opts.githubWebhookAddr, "github-webhook-addr", "127.0.0.1:3081", "listen address for the GitHub review webhook (put a TLS reverse proxy/tunnel in front; the endpoint is plain HTTP)")
	flag.StringVar(&opts.githubWebhookRepo, "github-webhook-repo", "", "restrict review to this repository (owner/name); empty accepts any repo")
	flag.StringVarP(&opts.outputFmt, "output-format", "o", "text", "output format: text | stream-json")
	flag.BoolVarP(&opts.noTools, "no-tools", "n", false, "disable the built-in file/shell tools")
	flag.StringArrayVar(&opts.allowedTools, "allowed-tools", nil, "restrict the model to these tools (repeatable, comma-separated, case-insensitive); empty means no restriction and --disallowed-tools wins on conflict")
	flag.StringVar(&opts.permissions, "permissions", "", "approval mode: read-only | ask | auto | full-access (default auto; env GOLDER_PERMISSIONS; switch at runtime with /permissions)")
	flag.StringArrayVar(&opts.disallowedTools, "disallowed-tools", nil, "remove these tools from the model's set (repeatable, comma-separated, case-insensitive); takes precedence over --allowed-tools")
	flag.BoolVarP(&opts.listSessions, "list-sessions", "l", false, "list stored interactive sessions and exit")
	flag.StringVarP(&opts.resumeID, "resume", "r", "", "resume the interactive session with this id")
	flag.BoolVarP(&opts.continueLast, "continue", "c", false, "resume the most recent interactive session")
	flag.BoolVarP(&opts.approve, "approve", "a", false, "trust the working directory for this run: skip the first-launch trust prompt and run side-effect tools without per-call confirmation")
	flag.BoolVar(&opts.noSkills, "no-skills", false, "disable skill discovery (do not load skills under ~/.agents/skills as /skill-name commands)")
	flag.BoolVar(&opts.noPromptTemplates, "no-prompt-templates", false, "disable prompt-template discovery (do not load ~/.golder/{commands,prompts}, .golder/prompts, config prompts, or --prompt-template); built-in slash commands are unaffected")
	flag.StringVar(&opts.systemPrompt, "system-prompt", "", "system prompt to use instead of the default coding-assistant prompt (mirrors pi --system-prompt)")
	flag.StringArrayVar(&opts.appendSystemPrompt, "append-system-prompt", nil, "append text or file contents to the system prompt; repeatable (mirrors pi --append-system-prompt)")
	flag.StringArrayVar(&opts.promptTemplates, "prompt-template", nil, "load a prompt template from a file or directory (non-recursive); repeatable (mirrors pi --prompt-template)")
	flag.StringVar(&opts.thinkingLevel, "thinking-level", "", "reasoning effort: off|minimal|low|medium|high|xhigh|max (overrides GOLDER_THINKING_LEVEL and config; default max)")
	flag.BoolVar(&opts.subagentRPC, "subagent-rpc", false, "internal: run as a process-isolated sub-agent JSON-RPC server over stdio (US-019)")
	flag.BoolVar(&opts.dream, "dream", false, "internal: run a memory-consolidation pass over the global/project memory scope, emit a Report JSON on stdout, and exit (SPEC §4.1)")
	flag.BoolVar(&opts.dreamDryRun, "dream-dry-run", false, "internal: with --dream, analyze and report without writing files or updating dream state (SPEC §5.5)")
	flag.BoolVar(&opts.noTUI, "no-tui", false, "use the line-based REPL instead of the full-screen TUI")
	flag.BoolVar(&opts.noAnimations, "no-animations", false, "disable TUI animations (also GOLDER_NO_ANIMATIONS=1; automatic over SSH)")
	flag.BoolVar(&opts.noAltScreen, "no-alt-screen", false, "use inline rendering instead of the alternate screen")
	flag.BoolVar(&opts.forceAltScreen, "alt-screen", false, "explicitly request the alternate screen (default; compatibility)")
	flag.BoolVar(&opts.mouse, "mouse", false, "no-op: mouse tracking is on by default (compatibility)")
	flag.BoolVar(&opts.noMouse, "no-mouse", false, "disable mouse tracking in SSH sessions (avoids SGR mouse reports after a hard disconnect)")
	flag.StringVar(&opts.sshCompat, "ssh-compat", "", "SSH output compatibility: off, coalesce, noscroll, or vt (default: coalesce over SSH)")
	flag.BoolVar(&opts.noUpdateCheck, "no-update-check", false, "disable automatic startup and hourly TUI update checks")
	flag.BoolVar(&opts.debug, "debug", false, "render diagnostic approval lines that are hidden by default")
	flag.StringVarP(&opts.cwd, "cwd", "C", "", "run as if golder was started in this directory (matches the Claude Agent SDK's cwd; like git -C): tool file access, trust, hooks, and project config all resolve against it")
	flag.BoolVarP(&opts.showVersion, "version", "v", false, "print version information and exit")
	// Extend the default pflag usage with a "Supported providers" block so
	// `--help` documents the values accepted by --provider (name → env var →
	// default base URL → protocol). The list is derived from the provider
	// registry, so it never drifts from the code.
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Usage of %s:\n", os.Args[0])
		fmt.Fprintln(out, "  golder workspace [run|status|stop] [flags]  integrated terminal workspace")
		fmt.Fprintln(out, "  /swarm                                   parallel workers in the interactive session")
		fmt.Fprintln(out, "  golder workspace --help                   workspace options")
		fmt.Fprintln(out, "  golder extensions list|doctor             extension and Skills overview")
		fmt.Fprintln(out, "  golder plugin --help                      CLI and legacy plugin management")
		fmt.Fprintln(out, "  golder mcp --help                         MCP service management")
		flag.PrintDefaults()
		cli.PrintProviderHelp(out)
	}
	flag.Parse()
	opts.printProvided = flag.CommandLine.Changed("print")
	diagtrace.Event("main", "flags parsed changed=%d", flag.CommandLine.NFlag())
	if opts.noAltScreen && opts.forceAltScreen {
		fmt.Fprintln(os.Stderr, "golder: --no-alt-screen and --alt-screen are mutually exclusive")
		exit(2)
	}
	switch strings.ToLower(strings.TrimSpace(opts.sshCompat)) {
	case "", "off", "coalesce", "noscroll", "vt":
	default:
		fmt.Fprintf(os.Stderr, "golder: --ssh-compat: unknown mode %q (want off, coalesce, noscroll, or vt)\n", opts.sshCompat)
		exit(2)
	}

	if opts.debug {
		_ = os.Setenv("GOLDER_DEBUG", "1")
	}

	// --cwd switches the process working directory before anything cwd-derived is
	// resolved (tool roots, trust, hooks, project config, git info). Doing it here
	// — after parse, before config overlay and dispatch — means every downstream
	// os.Getwd() sees the requested directory, so golder behaves as if it had been
	// launched there. A bad path is a usage error (exit 2) rather than a silent
	// fall-through to the original directory.
	if opts.cwd != "" {
		diagtrace.Event("main", "cwd set=true")
		if err := os.Chdir(opts.cwd); err != nil {
			fmt.Fprintf(os.Stderr, "golder: --cwd: %v\n", err)
			exit(2)
		}
	}

	// One state root. A release before this one kept config.toml, proxy.toml and
	// grants.json under ~/.config/golder while everything else lived in
	// ~/.golder; the move happens here, before anything reads those files, and
	// announces itself — silently relocating a file someone hand-edits would
	// leave them editing a path that no longer does anything.
	golderhome.MigrateLegacy(os.Getenv, func(msg string) {
		fmt.Fprintf(os.Stderr, "golder: %s\n", msg)
	})
	diagtrace.Event("main", "home migrate")

	// Overlay config.toml from the state root: file values replace built-in
	// defaults, but any flag the user set on the command line still wins
	// (CLI > file > default). A malformed file warns but does not abort —
	// defaults apply.
	cfg, cfgErr := config.LoadFileConfig(config.FileConfigPath())
	diagtrace.Event("main", "config loaded failed=%t", cfgErr != nil)
	if cfgErr != nil {
		fmt.Fprintf(os.Stderr, "golder: %v\n", cfgErr)
	} else {
		applyFileConfig(&opts, cfg, flag.CommandLine.Changed)
	}
	credential := launchcfg.ResolveCredential(opts.provider, opts.apiKey, opts.credentialRef)
	for _, warning := range credential.Warnings {
		fmt.Fprintf(os.Stderr, "golder: %s\n", warning)
	}
	opts.resolvedCredential = credential
	// Install the DLP layer before any run can build a request. A malformed
	// mode or audit path disables redaction rather than aborting the CLI: the
	// user asked to run the agent, and a startup failure would be a worse
	// trade-off than a loud warning. The default (empty mode) is "redact".
	redactErr := configureRedact(opts.redactCfg, opts.providerToken())
	if redactErr != nil {
		fmt.Fprintf(os.Stderr, "golder: redaction disabled: %v\n", redactErr)
		redact.SetDefault(nil)
	}
	diagtrace.Event("main", "redact configured failed=%t", redactErr != nil)
	permissionReport, grantsErr := permissionruntime.Initialize(os.Getenv)
	if grantsErr != nil {
		fmt.Fprintf(os.Stderr, "golder: %v\n", grantsErr)
		os.Exit(1)
	}
	for _, w := range permissionReport.Warnings {
		fmt.Fprintf(os.Stderr, "golder: %s\n", w)
	}
	diagtrace.Event("main", "grants open failed=%t", grantsErr != nil)
	// A bare provider name ("zai", "deepseek") means that provider's default
	// model (issue #564): canonicalize once here so every downstream consumer —
	// SetupEnv, the REPL/TUI live seeds, sub-agent children — carries a real
	// model id instead of routing the literal name to OpenRouter.
	// A provider selected without a model also starts on that provider's
	// declared default, the same rule /provider uses. The flag's global default
	// belongs to the default gateway; vendor-prefixed ids (Command Code's
	// deepseek/…, xiaomi/…) would otherwise be sent as the bare CLI default.
	opts.model = launchcfg.ResolveModel(opts.model, opts.provider, !flag.CommandLine.Changed("model") && cfg.Model == "" &&
		(flag.CommandLine.Changed("provider") || cfg.Provider != ""))

	// --version is a standalone action: print build metadata and exit.
	if opts.showVersion {
		fmt.Printf("golder %s (commit %s, built %s)\n", version, commit, date)
		exit(0)
	}

	// A prompt may also be supplied as positional args.
	if opts.prompt == "" {
		opts.prompt = strings.TrimSpace(strings.Join(flag.Args(), " "))
	}

	// `session resume <id>` (peeled above) feeds --resume unless explicitly set.
	if opts.resumeID == "" {
		opts.resumeID = sessionResumeID
	}

	diagtrace.Event("main", "dispatch begin")
	exit(dispatch(context.Background(), opts, os.Stdout, os.Stderr))
}

// exit closes the diagnostic trace before leaving: os.Exit skips defers, and a
// trace file missing its end line is indistinguishable from a crash.
func exit(code int) {
	diagtrace.Event("main", "exit code=%d", code)
	diagtrace.Close()
	os.Exit(code)
}

// exitToolWorker is only for the one-shot --tool-worker child. On Darwin the
// normal libc exit can block inside CoreAnalytics' atexit callback; this path
// still closes the diagnostic trace, then uses toolworker's platform exit.
func exitToolWorker(code int) {
	diagtrace.Event("main", "exit code=%d", code)
	diagtrace.Close()
	toolworker.Exit(code)
}

// applyFileConfig overlays config.toml values onto opts, but only for flags the
// user did not set on the command line (changed reports whether a flag name was
// explicitly passed). This yields the precedence: CLI flag > config file >
// default. Zero-valued config fields never override.
func applyFileConfig(opts *cliOptions, cfg config.FileConfig, changed func(string) bool) {
	launch := launchcfg.Overlay(launchcfg.Values{
		Model: opts.model, Provider: opts.provider, BaseURL: opts.baseURL,
		Protocol: opts.protocol, APIKey: opts.apiKey, CredentialRef: opts.credentialRef,
		ThinkingLevel: opts.thinkingLevel,
	}, cfg, changed)
	opts.model, opts.provider, opts.baseURL = launch.Model, launch.Provider, launch.BaseURL
	opts.protocol, opts.apiKey, opts.credentialRef = launch.Protocol, launch.APIKey, launch.CredentialRef
	opts.thinkingLevel = launch.ThinkingLevel
	if cfg.OutputFormat != "" && !changed("output-format") {
		opts.outputFmt = cfg.OutputFormat
	}
	if cfg.NoTools && !changed("no-tools") {
		opts.noTools = true
	}
	if cfg.NoSkills && !changed("no-skills") {
		opts.noSkills = true
	}
	if cfg.UpdateCheck != nil && !*cfg.UpdateCheck && !changed("no-update-check") {
		opts.noUpdateCheck = true
	}
	if cfg.Approve && !changed("approve") {
		opts.approve = true
	}
	if cfg.SystemPrompt != "" && !changed("system-prompt") {
		opts.systemPrompt = cfg.SystemPrompt
	}
	// The tool boundary follows the standard precedence (CLI > file > default)
	// rather than the additive treatment prompts get below. Merging would be the
	// wrong semantics for a security boundary: a user passing --allowed-tools to
	// widen what the file's allowed_tools narrowed must actually get the wider
	// set, not the intersection. Each flag overrides its own key independently:
	// --allowed-tools does not clear a file-level disallowed_tools, and because
	// deny wins on conflict a file deny survives a CLI allow — re-admitting a
	// file-denied tool requires overriding --disallowed-tools on the CLI.
	if len(cfg.AllowedTools) > 0 && !changed("allowed-tools") {
		opts.allowedTools = cfg.AllowedTools
	}
	if len(cfg.DisallowedTools) > 0 && !changed("disallowed-tools") {
		opts.disallowedTools = cfg.DisallowedTools
	}
	// prompts (settings tier) are additive with --prompt-template (CLI tier,
	// wired in #339), so they are always passed through when present.
	if len(cfg.Prompts) > 0 {
		opts.configPrompts = cfg.Prompts
	}
	// The [memory]/[checkpoint]/[compaction] tables have no CLI flags, so they
	// are resolved (with defaults) and overlaid unconditionally — an absent set
	// of tables yields the default-safe MemorySettings.
	opts.memory = cfg.ResolveMemorySettings()
	opts.redactCfg = cfg.Redact
	// The [dream] table also has no CLI flags; normalize it (defaults applied when
	// the table is absent) so the interactive startup trigger has a resolved
	// Config. NewConfig treats a nil enabled as true, so dream is on by default.
	opts.dreamCfg = dream.NewConfig(cfg.Dream.Enabled, cfg.Dream.IntervalDays, cfg.Dream.RecentSessions)
}

// startupThinkingLevel resolves the reasoning level a new session starts with.
// An explicit --thinking-level always wins; GOLDER_THINKING_LEVEL is the next
// most explicit layer (leave the argument empty so ResolveThinkingLevel reads
// it). Otherwise the level saved for the resolved provider/model is used, and
// finally the legacy top-level config.toml value.
func startupThinkingLevel(opts cliOptions, providerName, model string, changed func(string) bool) string {
	return launchcfg.StartupThinkingLevel(opts.thinkingLevel, providerName, model, changed("thinking-level"))
}

// configureRedact builds the process-wide redactor from the [redact] table and
// seeds it with golder's own credentials, so "run env" cannot echo a provider
// key whose shape the rule table does not know. The values are held in memory
// only; the audit log records hashes and rule names, never plaintext.
func configureRedact(cfg config.RedactConfig, apiKey string) error {
	mode, err := redact.ParseMode(cfg.Mode)
	if err != nil {
		return err
	}
	if mode == redact.Off {
		redact.SetDefault(nil)
		return nil
	}
	audit := cfg.Audit
	if audit == "" {
		audit = golderhome.File("redact-audit.jsonl")
	}
	r, err := redact.New(redact.Config{
		Mode:      mode,
		Entropy:   cfg.Entropy,
		Allow:     cfg.Allow,
		AuditPath: audit,
	})
	if err != nil {
		return err
	}
	if apiKey != "" {
		r.AddKnown(apiKey)
	}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || len(value) < 8 {
			continue
		}
		switch {
		case strings.HasSuffix(name, "_API_KEY"),
			strings.HasSuffix(name, "_TOKEN"),
			strings.HasSuffix(name, "_SECRET"):
			r.AddKnown(value)
		}
	}
	redact.SetDefault(r)
	return nil
}

// dispatch runs the resolved command and returns a process exit code, writing
// diagnostics to errOut. It is the run-assembly seam: every path (list, REPL,
// headless, subagent-rpc) is reached from here, so the CLI's behavior can be
// exercised without re-parsing flags. A returned code of 0 is success.
func dispatch(ctx context.Context, opts cliOptions, out, errOut io.Writer) int {
	// --subagent-rpc is a fully separate mode: speak the sub-agent JSON-RPC
	// protocol over stdio and exit. It is the subprocess end of process-isolated
	// sub-agents and shares nothing with the interactive/headless paths.
	if opts.subagentRPC {
		return headless.RunSubAgentRPC(ctx, os.Stdin, out, errOut)
	}

	// --dream is the subprocess consolidation mode (SPEC §4.1/§4.2): run one
	// memory-consolidation pass to completion, emit a single-line Report JSON on
	// stdout (progress/logs go to stderr), and exit 0 on success / 1 on failure.
	// It runs before any interactive/headless session assembly and honors -C/--cwd
	// for the project scope (applied above via os.Chdir). It shares nothing with
	// the REPL/headless paths.
	if opts.dream {
		return runDream(ctx, opts, out, errOut)
	}

	// --github-review is a standalone long-running mode: the isolated webhook
	// listener (issue #567). It shares nothing with interactive/headless paths.
	if opts.githubReview {
		return runGitHubReview(ctx, opts, errOut)
	}

	// --list-sessions is a standalone action: print and exit.
	if opts.listSessions {
		if err := headless.PrintSessions(out); err != nil {
			fmt.Fprintf(errOut, "golder: %v\n", err)
			return 1
		}
		return 0
	}

	// --continue resolves to the most recently updated session of the current
	// project. When this project has no sessions the newest session overall is
	// used instead, with a note naming its directory, so a cross-project
	// continue is possible but never silent. --resume <id> stays global: an
	// exact id is unambiguous.
	resumeID := opts.resumeID
	if opts.continueLast && resumeID == "" {
		cwd, _ := os.Getwd()
		id, note, err := headless.ContinueTarget(cwd)
		if err != nil {
			fmt.Fprintf(errOut, "golder: %v\n", err)
			return 1
		}
		if id == "" {
			fmt.Fprintln(errOut, "golder: no sessions to continue")
			return 1
		}
		if note != "" {
			fmt.Fprintln(errOut, "golder: "+note)
		}
		resumeID = id
	}

	// No prompt + an interactive terminal → start the interactive UI. By default
	// this is the full-screen TUI (US-001); --no-tui (or a non-terminal stdout)
	// forces the line-based REPL (US-003). A --resume id also enters the
	// interactive UI to continue an existing session. No prompt with a
	// non-terminal stdout (pipe/CI) and no resume is an error, since there is
	// nothing to run and nothing to interact with.
	if opts.prompt == "" {
		isTTY := ui.StdoutIsTerminal()
		if resumeID == "" && !isTTY {
			fmt.Fprintln(errOut, "golder: no prompt (use -p \"...\" or positional args)")
			return 2
		}
		if startupUpdateAllowed(opts, out) {
			if done, code := startupUpdate(ctx, version, os.Stdin, out, errOut); done {
				return code
			}
		}
		env, err := run.SetupEnv(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.providerToken(), opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, run.NewToolPolicy(opts.allowedTools, opts.disallowedTools), run.SetupOptions{LaunchCredentialNamed: opts.credentialIsNamed()})
		if err != nil {
			fmt.Fprintf(errOut, "golder: %v\n", err)
			return setupExitCode(err)
		}
		if !applyPermissionsFlag(&env, opts.permissions, errOut) {
			return 2
		}
		if env.Extensions != nil {
			defer env.Extensions.Close()
		}
		if env.Memory != nil {
			defer env.Memory.Close()
		}
		thinking, err := run.ResolveThinkingLevel(startupThinkingLevel(opts, env.ProviderName, opts.model, flag.CommandLine.Changed))
		if err != nil {
			fmt.Fprintf(errOut, "golder: %v\n", err)
			return 2
		}
		// Refresh the models.dev reasoning catalog off the hot path when it is
		// stale or missing, so the /model picker's level stage has
		// real per-model levels without any session blocking on the network.
		// Interactive sessions only: a one-shot -p run never opens the picker.
		provider.StartBackgroundReasoningCatalogRefresh()
		if shouldUseTUI(opts, isTTY) {
			if err := tui.Run(tui.Options{
				Model:        opts.model,
				ProviderName: env.ProviderName,
				Provider:     env.Provider,
				BaseURL:      opts.baseURL,
				Protocol:     opts.protocol,
				Credentials:  env.Credentials,
				Version:      version,
				NewSwarmBackend: func(version string) manager.Backend {
					return workspacebackend.NewWorkspaceBackend(version)
				},
				NoUpdateCheck:     opts.noUpdateCheck,
				ThinkingLevel:     thinking,
				Tools:             env.Tools,
				ToolPolicy:        run.NewToolPolicy(opts.allowedTools, opts.disallowedTools),
				EnableComputer:    !opts.noTools,
				SysPrompt:         env.SysPrompt,
				Prompt:            env.Prompt,
				ResumeID:          resumeID,
				Approve:           opts.approve,
				Skills:            env.Skills,
				Extensions:        env.Extensions,
				ConfigPrompts:     opts.configPrompts,
				CliPrompts:        opts.promptTemplates,
				NoPromptTemplates: opts.noPromptTemplates,
				Permissions:       env.Permissions,
				ReviewNotes:       env.ReviewNotes,
				Budget:            env.Budget,
				MaxContext:        opts.memory.MaxContext,
				HistoryPath:       promptHistoryPath(),
				NoAnimations:      opts.noAnimations,
				NoAltScreen:       opts.noAltScreen,
				ForceAltScreen:    opts.forceAltScreen,
				ForceMouse:        opts.mouse,
				NoMouse:           opts.noMouse,
				SSHCompat:         opts.sshCompat,
			}); err != nil {
				fmt.Fprintf(errOut, "golder: %v\n", err)
				if errors.Is(err, tui.ErrInputClosed) {
					fmt.Fprintln(errOut, "golder: the terminal is gone; reconnect and resume with `golder --continue`")
				}
				return 1
			}
			return 0
		}
		if err := repl.Run(repl.Options{
			Model:             opts.model,
			ProviderName:      env.ProviderName,
			Provider:          env.Provider,
			BaseURL:           opts.baseURL,
			Protocol:          opts.protocol,
			Credentials:       env.Credentials,
			ThinkingLevel:     thinking,
			Tools:             env.Tools,
			SysPrompt:         env.SysPrompt,
			Prompt:            env.Prompt,
			ResumeID:          resumeID,
			Approve:           opts.approve,
			Skills:            env.Skills,
			Extensions:        env.Extensions,
			ConfigPrompts:     opts.configPrompts,
			CliPrompts:        opts.promptTemplates,
			NoPromptTemplates: opts.noPromptTemplates,
			Dream:             opts.dreamCfg,
			Permissions:       env.Permissions,
			ReviewNotes:       env.ReviewNotes,
			Budget:            env.Budget,
			MaxContext:        opts.memory.MaxContext,
		}); err != nil {
			fmt.Fprintf(errOut, "golder: %v\n", err)
			return 1
		}
		return 0
	}

	mode, err := headless.ParseOutputMode(opts.outputFmt)
	if err != nil {
		fmt.Fprintf(errOut, "golder: %v\n", err)
		return 2
	}

	env, err := run.SetupEnv(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.providerToken(), opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, run.NewToolPolicy(opts.allowedTools, opts.disallowedTools), run.SetupOptions{LaunchCredentialNamed: opts.credentialIsNamed()})
	if err != nil {
		fmt.Fprintf(errOut, "golder: %v\n", err)
		return setupExitCode(err)
	}
	if !applyPermissionsFlag(&env, opts.permissions, errOut) {
		return 2
	}
	if env.Extensions != nil {
		defer env.Extensions.Close()
	}
	if env.Memory != nil {
		defer env.Memory.Close()
	}
	return headless.Run(ctx, headless.RunParams{
		Mode:          mode,
		Env:           env,
		Prompt:        opts.prompt,
		Model:         opts.model,
		ThinkingLevel: startupThinkingLevel(opts, env.ProviderName, opts.model, flag.CommandLine.Changed),
		ResumeID:      resumeID,
		MaxContext:    opts.memory.MaxContext,
	}, out, errOut)
}

// setupExitCode maps a run.SetupEnv failure to a process exit code. A bad tool
// policy is a usage error (2), matching --cwd and --output-format; everything
// else — provider resolution, prompt assembly — is a runtime failure (1).
func setupExitCode(err error) int {
	var policyErr *run.ToolPolicyError
	if errors.As(err, &policyErr) {
		return 2
	}
	return 1
}

// applyPermissionsFlag overrides the approval mode resolved from the
// environment when --permissions is set. The state object is shared with the
// already-assembled tool set, so mutating it here reaches every gate. An
// unknown value is a usage error (exit 2).
func applyPermissionsFlag(env *run.Env, value string, errOut io.Writer) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	mode, ok := permissions.Parse(value)
	if !ok {
		fmt.Fprintf(errOut, "golder: --permissions: unknown mode %q (read-only|ask|auto|full-access)\n", value)
		return false
	}
	if env.Permissions != nil {
		env.Permissions.Set(mode)
	}
	return true
}

// runGitHubReview serves the isolated GitHub ready-for-review webhook
// (issue #567). The secret is resolved indirectly — the flag names the env var
// that carries the high-entropy shared secret — so it never sits in config or
// the process list. The provider/environment resolve through the normal
// SetupEnv chain, but each review run executes only the read-only tool subset.
func runGitHubReview(ctx context.Context, opts cliOptions, errOut io.Writer) int {
	secret := strings.TrimSpace(os.Getenv(strings.TrimSpace(opts.githubWebhookSecretEnv)))
	if secret == "" {
		fmt.Fprintf(errOut, "golder: --github-review requires a webhook secret in $%s\n", opts.githubWebhookSecretEnv)
		return 2
	}
	env, err := run.SetupEnv(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.providerToken(), opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, run.NewToolPolicy(opts.allowedTools, opts.disallowedTools), run.SetupOptions{LaunchCredentialNamed: opts.credentialIsNamed()})
	if err != nil {
		fmt.Fprintf(errOut, "golder: %v\n", err)
		return setupExitCode(err)
	}
	if !applyPermissionsFlag(&env, opts.permissions, errOut) {
		return 2
	}
	if env.Extensions != nil {
		defer env.Extensions.Close()
	}
	if env.Memory != nil {
		defer env.Memory.Close()
	}
	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "golder: %v\n", err)
		return 1
	}
	srv := &webhook.Server{
		Secret:       secret,
		Repo:         opts.githubWebhookRepo,
		Store:        store,
		Workspace:    env.Cwd,
		Model:        opts.model,
		ProviderName: env.ProviderName,
		SysPrompt:    env.SysPrompt,
		Provider:     env.Provider,
		Runner:       nil, // set below via DefaultRunner once srv is built
	}
	srv.Runner = srv.DefaultRunner()
	fmt.Fprintf(errOut, "golder: github review webhook listening on %s (repo filter: %q; TLS reverse proxy required in front)\n", opts.githubWebhookAddr, opts.githubWebhookRepo)
	httpSrv := &http.Server{Addr: opts.githubWebhookAddr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(errOut, "golder: webhook listener: %v\n", err)
			return 1
		}
	case <-ctx.Done():
		_ = httpSrv.Shutdown(context.Background())
	}
	return 0
}

// runDream executes the subprocess memory-consolidation pass (SPEC §4.1/§4.2).
// It runs dream.Runner to completion, marshals the resulting Report as a single
// line of JSON on stdout (the parent/scheduler parses this), and returns the
// process exit code: 0 on success (including a "skipped" run when another dream
// holds the lock) or 1 on failure. Progress and diagnostics go to errOut. The
// project scope comes from the working directory, which -C/--cwd already applied
// via os.Chdir before dispatch, so an empty ProjectDir here resolves to cwd.
func runDream(ctx context.Context, opts cliOptions, out, errOut io.Writer) int {
	projectDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(errOut, "golder: dream: %v\n", err)
		return 1
	}
	// The dream pass reuses the main-session model (SPEC Q3): resolve the same
	// model/provider/api-key tuple cmd/golder already overlaid from flags+config,
	// and inject a real LLM-backed Consolidator so `golder --dream` performs the
	// semantic merge/prune step (not just the deterministic dedup/path-clean).
	thinking, err := run.ResolveThinkingLevel(opts.thinkingLevel)
	if err != nil {
		fmt.Fprintf(errOut, "golder: dream: %v\n", err)
		return 1
	}
	cons, err := dream.NewLLMConsolidator(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.providerToken(), thinking)
	if err != nil {
		fmt.Fprintf(errOut, "golder: dream: %v\n", err)
		return 1
	}
	r := &dream.Runner{Consolidator: cons}
	report, err := r.Run(ctx, dream.RunOptions{
		DryRun:     opts.dreamDryRun,
		ProjectDir: projectDir,
	})
	if err != nil {
		fmt.Fprintf(errOut, "golder: dream: %v\n", err)
		return 1
	}
	// Single-line JSON on stdout is the stdout contract (SPEC §4.2). Encoder
	// writes a trailing newline, keeping the report one line.
	if err := json.NewEncoder(out).Encode(report); err != nil {
		fmt.Fprintf(errOut, "golder: dream: encode report: %v\n", err)
		return 1
	}
	return 0
}

// shouldUseTUI is the pure entry-gating predicate for the no-prompt path
// (US-001, SPEC 4.2/5.2): the full-screen TUI is used only when stdout is a TTY
// and --no-tui was not set. --no-tui or a non-terminal stdout always forces the
// line-based REPL. Keeping the decision in a side-effect-free function lets the
// gating be unit-tested without a real terminal or spawning Bubble Tea (see
// TestDispatchTUIGating); dispatch handles the non-TTY/no-resume usage error
// before calling this, so it only decides TUI-vs-REPL for the interactive case.
func shouldUseTUI(opts cliOptions, isTTY bool) bool {
	return isTTY && !opts.noTUI
}

// promptHistoryPath resolves the global prompt-history file for the TUI:
// $GOLDER_HOME/history.jsonl (or ~/.golder/history.jsonl). It returns "" when
// the home directory cannot be resolved, which disables prompt history rather
// than writing somewhere unexpected.
func promptHistoryPath() string {
	dir := run.ConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, history.FileName)
}

// peelSessionResumeID extracts the id from a `session resume <id>` argv,
// rewriting *argv in place to drop both words so the rest of main sees a
// normal invocation. It returns "" when argv is not a resume invocation (no
// rewrite). A bare `session resume` without an id is a usage error (exit 2),
// reported here since the session subcommand dispatcher only runs later.
func peelSessionResumeID(argv *[]string) string {
	a := *argv
	if len(a) > 3 && a[1] == "session" && a[2] == "resume" {
		id := a[3]
		*argv = append([]string{a[0]}, a[4:]...)
		return id
	}
	if len(a) == 3 && a[1] == "session" && a[2] == "resume" {
		fmt.Fprintln(os.Stderr, "usage: golder session resume <session-id>")
		exit(2)
	}
	return ""
}
