package run

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/runtime"
)

type SetupOptions struct {
	NoExtensions bool
	// ProviderEnv is a private, explicitly scoped lookup for provider setup.
	// Nil preserves the ordinary process environment.
	ProviderEnv func(string) string
	// NoAmbientCredentials keeps a managed worker on its handed-off route.
	NoAmbientCredentials bool
	// LaunchCredentialNamed reports that the launch apiKey came from a named
	// credential reference. SetupEnv keeps it in the named layer instead of
	// recording it as an explicit override, so the displayed source is accurate.
	LaunchCredentialNamed bool
	// NoTuios excludes the terminal multiplexer tools, including from task
	// children, even when the process inherited a tuios environment.
	NoTuios bool
	// Cwd overrides the process working directory for this assembled environment
	// without calling os.Chdir. Desktop projects use it to keep multiple project
	// roots in one process; CLI callers leave it empty.
	Cwd string
}

// InstallExtensions publishes a complete catalog at turn boundaries, on the
// loop goroutine. Both model declarations and execution see the same registry.
func InstallExtensions(cfg *runtime.RunConfig, m *extensions.Manager, prompt runtime.PromptInputs) {
	if cfg.Batch.Registry == nil {
		return
	}
	var skillNames map[string]string
	if m == nil {
		skillNames = skillPaths(prompt.Skills)
	}
	cfg.Batch.SkillReadName = func(args json.RawMessage) string {
		if len(skillNames) == 0 {
			return ""
		}
		var read struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(args, &read) != nil || read.Path == "" {
			return ""
		}
		if filepath.IsAbs(read.Path) {
			return skillNames[filepath.Clean(read.Path)]
		}
		return skillNames[filepath.Join(prompt.WorkingDir, read.Path)]
	}
	if m == nil {
		return
	}
	observer := cfg.ObserveEvent
	cfg.ObserveEvent = func(ev agentcore.AgentEvent) {
		if observer != nil {
			observer(ev)
		}
		m.Observe(ev)
	}
	reg := cfg.Batch.Registry
	var base []agentcore.AgentTool
	for _, t := range reg.List() {
		if _, ok := t.(interface{ ManagedExtension() }); !ok {
			base = append(base, t)
		}
	}
	last := ^uint64(0)
	prior := cfg.SyncTools
	cfg.SyncTools = func(ctx context.Context, ac *agentcore.AgentContext) {
		if prior != nil {
			prior(ctx, ac)
		}
		m.RefreshDirty(ctx)
		rev := m.Revision()
		if last == rev {
			return
		}
		all := append(append([]agentcore.AgentTool{}, base...), m.Tools()...)
		if e := reg.ReplaceAll(all); e != nil {
			fmt.Fprintf(os.Stderr, "golder: extension catalog rejected: %v\n", e)
			return
		}
		ac.Tools = reg.List()
		// A tool batch joins before the loop publishes its next catalog, so
		// all parallel reads in the same batch see one immutable snapshot.
		skills := m.Skills()
		skillNames = skillPaths(skills)
		if prompt.WorkingDir != "" {
			p := prompt
			p.Tools = ac.Tools
			p.Skills = skills
			if text, e := p.Build(); e == nil {
				ac.SystemPrompt = text
			}
		}
		last = rev
	}
}

// skillPaths indexes only advertised Skill files, never reference files or
// arbitrary files with the same basename. Resolve known aliases when taking
// the snapshot; a model-supplied read path needs no additional filesystem I/O.
func skillPaths(skills []*runtime.Skill) map[string]string {
	paths := make(map[string]string, len(skills))
	for _, skill := range skills {
		if skill == nil || skill.Path == "" || skill.Frontmatter.DisableModelInvocation {
			continue
		}
		if abs, err := filepath.Abs(skill.Path); err == nil {
			paths[abs] = skill.Frontmatter.Name
			paths[permissions.Canonical(abs)] = skill.Frontmatter.Name
		}
	}
	return paths
}
