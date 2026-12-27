// Command golder-gui is the Golder desktop app: MyGo's native UI over the same
// run, session and permission layers the CLI and TUI use.
//
//	golder-gui [-cwd DIR] [-model ID] [-provider NAME] [-resume ID] [-approve]
//
// It is a separate binary. The `golder` CLI/TUI never imports MyGo and is not
// affected by this command's dependencies.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/gui/mygoui"
	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/launchcfg"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/permissionruntime"
	"github.com/getan/golder/internal/proc"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/resourceguard"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/seatbelt"
	"github.com/getan/golder/internal/toolworker"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	provider.SetGolderClientVersion(version)
	if len(os.Args) > 1 && os.Args[1] == resourceguard.GuardianHelperFlag {
		proc.Rename(proc.RoleGuardian)
		if err := resourceguard.RunGuardianFromFD(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "golder-gui:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == browserpool.HelperFlag {
		if err := browserpool.RunHelper(context.Background(), os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// This entry point runs in the freshly allocated pane child, before GUI
	// initialization, flags, configuration, or credentials are accessed.
	if len(os.Args) > 1 && os.Args[1] == seatbelt.TerminalBootstrapFlag {
		if err := seatbelt.ExecTerminalSandbox(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "golder-gui: terminal sandbox:", err)
			os.Exit(1)
		}
		return
	}
	// File tools re-exec this GUI binary inside their per-call sandbox. Serve
	// the worker protocol before parsing GUI flags or loading user state.
	if len(os.Args) > 1 && os.Args[1] == toolworker.Flag {
		if err := toolworker.Serve(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "golder-gui: tool worker:", err)
			os.Exit(1)
		}
		return
	}
	agenttool.SetDefaultResourceAdmission(agenttool.GuardianAdmission{Client: resourceguard.NewGuardianClient()})
	if err := configureTerminalLauncher(); err != nil {
		fmt.Fprintf(os.Stderr, "golder-gui: terminal sandbox launcher: %v\n", err)
	}
	permissionReport, err := permissionruntime.Initialize(os.Getenv)
	if err != nil {
		log.Fatalf("golder-gui: %v", err)
	}
	for _, warning := range permissionReport.Warnings {
		fmt.Fprintln(os.Stderr, "golder-gui:", warning)
	}
	var (
		cwd          = flag.String("cwd", "", "project directory to run the agent in")
		model        = flag.String("model", "", "model id (default: config.toml, else the runtime default)")
		providerName = flag.String("provider", "", "provider name")
		baseURL      = flag.String("base-url", "", "provider endpoint override")
		protocol     = flag.String("protocol", "", "wire protocol override")
		apiKey       = flag.String("api-key", "", "API key override (prefer the provider's environment variable)")
		resume       = flag.String("resume", "", "session id to resume")
		approve      = flag.Bool("approve", false, "trust the project directory for this run")
		noTools      = flag.Bool("no-tools", false, "start without tools")
		noSkills     = flag.Bool("no-skills", false, "start without skills")
	)
	flag.Parse()
	changed := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { changed[f.Name] = true })

	if strings.TrimSpace(*cwd) != "" {
		if err := os.Chdir(*cwd); err != nil {
			log.Fatalf("golder-gui: %v", err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		log.Fatalf("golder-gui: %v", err)
	}
	wd, graphicalFallback, err := appsession.ResolveLaunchProject(wd, changed["cwd"] && strings.TrimSpace(*cwd) != "")
	if err != nil {
		log.Fatalf("golder-gui: %v", err)
	}
	if graphicalFallback {
		if err := os.Chdir(wd); err != nil {
			log.Fatalf("golder-gui: %v", err)
		}
	}

	cfg, cfgErr := config.LoadFileConfig(config.FileConfigPath())
	if cfgErr != nil {
		// A malformed config is reported, not silently ignored; the app still
		// starts with explicit flags and built-in defaults.
		fmt.Fprintf(os.Stderr, "golder-gui: %v\n", cfgErr)
		cfg = config.FileConfig{}
	}

	launch := launchcfg.Overlay(launchcfg.Values{
		Model: *model, Provider: *providerName, BaseURL: *baseURL,
		Protocol: *protocol, APIKey: *apiKey,
	}, cfg, func(name string) bool { return changed[name] })
	if launch.Model == "" && launch.Provider != "" {
		if spec, ok := provider.LookupProviderSpec(launch.Provider); ok {
			launch.Model = spec.DefaultModel
		}
	}
	modelID := provider.CanonicalizeModel(launch.Model)
	defaults := runtime.DefaultConfigLayer()
	if modelID == "" && defaults.Model != nil {
		modelID = *defaults.Model
	}
	thinking := thinkingLevel(launch.ThinkingLevel)
	if thinking == "" && defaults.ThinkingLevel != nil {
		thinking = agentcore.ThinkingLevel(*defaults.ThinkingLevel)
	}
	credential := launchcfg.ResolveCredential(launch.Provider, launch.APIKey, launch.CredentialRef)
	for _, warning := range credential.Warnings {
		fmt.Fprintf(os.Stderr, "golder-gui: %s\n", warning)
	}
	maxContext, _ := cfg.Compaction.ResolveMaxContext()
	memoryEnabled := cfg.Memory.Resolve().Enabled
	browserHosts := newNativeBrowserHosts()
	agenttool.ConfigureNativeBrowserLauncher(browserHosts.Start)
	agenttool.ConfigureNativeBrowserAborter(browserHosts.Abort)
	defer agenttool.ConfigureNativeBrowserAborter(nil)
	defer agenttool.ConfigureNativeBrowserLauncher(nil)
	defer browserHosts.Close()

	projectFactory := func(ctx context.Context, cwd string, setup appsession.ProjectSetup) (run.Env, error) {
		if err := ctx.Err(); err != nil {
			return run.Env{}, err
		}
		return run.SetupEnv(
			setup.Model, setup.BaseURL, setup.Protocol, setup.ProviderName, setup.APIKey,
			*noTools, *noSkills, "", nil, memoryEnabled, run.ToolPolicy{}, run.SetupOptions{Cwd: cwd, NoTuios: true},
		)
	}
	env, err := projectFactory(context.Background(), wd, appsession.ProjectSetup{
		Model: modelID, ProviderName: launch.Provider, BaseURL: launch.BaseURL,
		Protocol: launch.Protocol, APIKey: credential.ResolvedValue(),
	})
	if err != nil {
		log.Fatalf("golder-gui: %v", err)
	}

	ctrl := appsession.New(appsession.Options{
		Model:          modelID,
		ProviderName:   env.ProviderName,
		Provider:       env.Provider,
		BaseURL:        launch.BaseURL,
		Protocol:       launch.Protocol,
		Credentials:    env.Credentials,
		Version:        version,
		ThinkingLevel:  thinking,
		Tools:          env.Tools,
		SysPrompt:      env.SysPrompt,
		Prompt:         env.Prompt,
		ResumeID:       *resume,
		Approve:        *approve,
		Skills:         env.Skills,
		Extensions:     env.Extensions,
		ConfigPrompts:  cfg.Prompts,
		Permissions:    env.Permissions,
		ReviewNotes:    env.ReviewNotes,
		Budget:         env.Budget,
		MaxContext:     maxContext,
		Memory:         env.Memory,
		ProjectFactory: projectFactory,
		GUI:            true,
		Cwd:            env.Cwd,
		Warn:           os.Stderr,
	})
	if err := ctrl.Open(context.Background()); err != nil {
		log.Fatalf("golder-gui: %v", err)
	}
	defer ctrl.Close()
	if graphicalFallback {
		if err := ctrl.SelectProject(wd); err != nil {
			fmt.Fprintf(os.Stderr, "golder-gui: cannot select launch project: %v\n", err)
		}
	}

	if err := mygoui.New(ctrl).Run(); err != nil {
		log.Fatalf("golder-gui: %v", err)
	}
}

func configureTerminalLauncher() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return seatbelt.ConfigureTerminalLauncher(executable)
}

func thinkingLevel(s string) agentcore.ThinkingLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "minimal":
		return agentcore.ThinkingMinimal
	case "low":
		return agentcore.ThinkingLow
	case "medium":
		return agentcore.ThinkingMedium
	case "high":
		return agentcore.ThinkingHigh
	case "xhigh":
		return agentcore.ThinkingXHigh
	case "max":
		return agentcore.ThinkingMax
	case "off":
		return agentcore.ThinkingOff
	default:
		return ""
	}
}
