package runtime

// Tests for system-prompt assembly (US-021, #40): the base instruction, the
// environment block, and — the acceptance-critical part — the general-to-
// specific ordering of AGENTS.md injection from a root directory down to the
// working directory. AGENTS.md layout is faked via PromptConfig.ReadFile so the
// ordering is asserted without touching disk.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixedTime is a deterministic clock for the environment block.
func fixedTime() time.Time { return time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC) }

// TestBuildSystemPromptBaseAndEnv verifies the base instruction and environment
// block (cwd, OS, date) are present, with no AGENTS.md when none exist.
func TestBuildSystemPromptBaseAndEnv(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.HasPrefix(got, DefaultBaseInstruction) {
		t.Errorf("prompt should start with the default base instruction, got:\n%s", got)
	}
	if !strings.Contains(got, "Working directory: /work/proj") {
		t.Errorf("environment block missing working directory:\n%s", got)
	}
	if !strings.Contains(got, "Date: 2026-07-10") {
		t.Errorf("environment block missing date:\n%s", got)
	}
	if strings.Contains(got, "Project instructions") {
		t.Errorf("no AGENTS.md exists, but prompt injected one:\n%s", got)
	}
}

// TestBuildSystemPromptAdvertisesTaskFanout verifies the base instruction tells
// the model about the generic task tool: that it dispatches an independent
// sub-agent (delegation) and that multiple task calls in one message run in
// parallel (fan-out, US-008/#458).
func TestBuildSystemPromptAdvertisesTaskFanout(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	lower := strings.ToLower(got)
	if !strings.Contains(lower, "task tool") {
		t.Errorf("prompt should advertise the task tool:\n%s", got)
	}
	if !strings.Contains(lower, "sub-agent") || !strings.Contains(lower, "independent") {
		t.Errorf("prompt should describe the task tool as an independent sub-agent (delegation):\n%s", got)
	}
	if !strings.Contains(lower, "parallel") {
		t.Errorf("prompt should state that multiple task calls run in parallel (fan-out):\n%s", got)
	}
	if !strings.Contains(lower, "single message") {
		t.Errorf("prompt should tell the model to batch independent task calls into one message:\n%s", got)
	}
}

// Delegation needs an explicit request: depth, research or a "thorough"
// analysis is not permission to spawn. Once authorized, the critical-path test
// keeps blocking work local, and the shared-worktree safeguards still apply.
func TestBuildSystemPromptGuidesTaskDelegation(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	lower := strings.ToLower(got)
	for _, want := range []string{
		"explicitly ask for sub-agents",
		"do not count as permission to spawn",
		"blocking step",
		"sidecar subtask",
		"run independently",
		"whole job you could do yourself",
		"do not duplicate work",
		"quick lookups and small edits directly",
		"context=fresh",
		"context=fork",
		"file ownership and acceptance checks",
		"non-overlapping files",
		"separate worktrees",
		"do meaningful non-overlapping work",
		"waiting by reflex",
		"review and integrate",
		"neither context mode grants additional tools or permissions",
	} {
		if !strings.Contains(lower, strings.ToLower(want)) {
			t.Errorf("prompt should guide task delegation, missing %q:\n%s", want, got)
		}
	}
	for name, guidance := range map[string]string{"system guide": taskGuide, "tool description": taskDescription} {
		for _, obsolete := range []string{"at least three", "three or more", "preferably read-only", "read-only analysis", "not for a single job", "save time", "single substantial task", "intermediate output"} {
			if strings.Contains(strings.ToLower(guidance), obsolete) {
				t.Errorf("%s still contains outdated delegation wording %q", name, obsolete)
			}
		}
	}
	if !strings.Contains(taskDescription, taskGuide) {
		t.Error("tool description and system prompt must use the same delegation policy")
	}
	for _, want := range []string{"assigned files", "preserve unrelated changes", "validate the task", "report blockers", "tests run", "cannot spawn further sub-agents"} {
		if !strings.Contains(taskSystemPrompt, want) {
			t.Errorf("child instructions are missing %q", want)
		}
	}
}

// A task without a stated plan is the complaint this guide answers: say the
// approach first, then work, and ask before an expensive fork.
func TestBuildSystemPromptOpensWithAPlan(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	for _, want := range []string{
		"Open with the plan",
		"ask the one question that decides it",
		"no narration after that",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt should state the opening plan rule, missing %q:\n%s", want, got)
		}
	}
	// It belongs near the front: before the todo guide it qualifies.
	if strings.Index(got, "Open with the plan") > strings.Index(got, "When a request needs multiple steps or tools") {
		t.Error("the plan rule should precede the todo guide")
	}
}

// The todo guide must preserve the simple-task escape hatch: a one-shot lookup
// may call its tool directly, while multi-step work starts with todo.
func TestBuildSystemPromptTodoGuideAllowsSimpleTasks(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	for _, want := range []string{
		"multiple steps or tools",
		"simple one-shot lookup or single-step action does not need a todo list",
		"If the first tool call shows more steps remain",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("todo guide missing %q:\n%s", want, got)
		}
	}
}

// TestBuildSystemPromptAdvertisesBatchedToolCalls: the base instruction must
// teach the batch contract — independent calls in ONE message run in parallel
// (the codex "parallelize tool calls" rule, adapted to golder's batch
// executor), and a chained shell command renders as one card.
func TestBuildSystemPromptAdvertisesBatchedToolCalls(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	lower := strings.ToLower(got)
	if !strings.Contains(lower, "single message") || !strings.Contains(lower, "in parallel") {
		t.Errorf("prompt should tell the model that batched calls in one message run in parallel:\n%s", got)
	}
	if !strings.Contains(lower, "read") || !strings.Contains(lower, "grep") {
		t.Errorf("prompt should name the read-only tools that benefit from batching:\n%s", got)
	}
	if !strings.Contains(lower, "chain") {
		t.Errorf("prompt should discourage chaining unrelated shell commands:\n%s", got)
	}
}

// TestBuildSystemPromptApprovalGuide pins the capability-approval etiquette:
// the model must batch calls that share a capability, distinguish one-shot
// risk-reviewer/sandbox/network refusals from recorded path refusals, allow a
// fresh decision after new authorization or a switch to ask mode, allow one
// reviewed safe-to-repeat PTY retry, avoid absolute $HOME operands, and ask for
// boundary/network grants up front.
func TestBuildSystemPromptApprovalGuide(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	lower := strings.ToLower(got)
	for _, want := range []string{
		"capability answers for one call",
		"not permanent bans",
		"decided fresh",
		"permission mode changed to ask",
		"refused earlier in this session",
		"explicitly asks you to run the same call again",
		"401/403",
		"pseudo-terminal",
		"request one reviewed",
		"the reviewer decides under auto and the user under ask",
		"never repeat a command whose effects",
		"in-process or unit test",
		"absolute $home path",
		"/boundary readable|writable add",
		"network intent up front",
	} {
		if !strings.Contains(lower, want) {
			t.Errorf("approval guide missing %q:\n%s", want, got)
		}
	}
	for _, banned := range []string{
		"never repeat the same",
		"treat a refusal as final",
	} {
		if strings.Contains(lower, banned) {
			t.Errorf("approval guide still treats a refusal as permanent (%q):\n%s", banned, got)
		}
	}
}

func TestPermissionGuidesDistinguishOneShotRefusals(t *testing.T) {
	for name, guide := range map[string]string{
		"approvalGuide": approvalGuide,
		"sandboxGuide":  sandboxGuide,
	} {
		lower := strings.ToLower(guide)
		if strings.Contains(lower, "never repeat the same") {
			t.Errorf("%s still treats every refusal as permanently unretryable", name)
		}
		for _, want := range []string{"decided fresh", "ask"} {
			if !strings.Contains(lower, want) {
				t.Errorf("%s missing one-shot/ask guidance %q", name, want)
			}
		}
	}
}

// TestBuildSystemPromptGlobalInstructions: the user-wide AGENTS.md under the
// state root is injected before the project chain, so repository instructions
// can refine it rather than replace it.
func TestBuildSystemPromptGlobalInstructions(t *testing.T) {
	global := filepath.Clean("/home/u/.golder/AGENTS.md")
	root := filepath.Clean("/repo")
	wd := filepath.Join(root, "api")
	files := map[string]string{
		global:                              "GLOBAL PREFERENCES",
		filepath.Join(root, agentsFileName): "ROOT CONVENTIONS",
		filepath.Join(wd, agentsFileName):   "API CONVENTIONS",
	}
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir:             wd,
		Root:                   root,
		GlobalInstructionsPath: global,
		Now:                    fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if c, ok := files[path]; ok {
				return []byte(c), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	iGlobal := strings.Index(got, "GLOBAL PREFERENCES")
	iRoot := strings.Index(got, "ROOT CONVENTIONS")
	iAPI := strings.Index(got, "API CONVENTIONS")
	if iGlobal < 0 || iRoot < 0 || iAPI < 0 {
		t.Fatalf("all instruction files must be injected, got:\n%s", got)
	}
	if !(iGlobal < iRoot && iRoot < iAPI) {
		t.Errorf("ordering = global@%d root@%d api@%d, want global → root → api:\n%s", iGlobal, iRoot, iAPI, got)
	}
	if !strings.Contains(got, "# User instructions ("+global+")") {
		t.Errorf("global block should be labelled as user instructions:\n%s", got)
	}
}

// TestBuildSystemPromptGlobalInstructionsBestEffort: a state-root AGENTS.md
// that cannot be read must not fail the run. Unlike a project file (where a
// real I/O error is surfaced), the user-wide file is a convenience.
func TestBuildSystemPromptGlobalInstructionsBestEffort(t *testing.T) {
	global := filepath.Clean("/home/u/.golder/AGENTS.md")
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir:             "/work/proj",
		GlobalInstructionsPath: global,
		Now:                    fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if path == global {
				return nil, os.ErrPermission
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("unreadable global instructions must not fail the prompt: %v", err)
	}
	if strings.Contains(got, "User instructions") {
		t.Errorf("unreadable global instructions produced a block:\n%s", got)
	}
}

// TestBuildSystemPromptGlobalInstructionsDedup: when the working directory is
// the state root itself, the same AGENTS.md must not be injected twice (once as
// user-wide, once as the working directory's project file).
func TestBuildSystemPromptGlobalInstructionsDedup(t *testing.T) {
	wd := filepath.Clean("/home/u/.golder")
	global := filepath.Join(wd, agentsFileName)
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir:             wd,
		Root:                   wd,
		GlobalInstructionsPath: global,
		Now:                    fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if path == global {
				return []byte("ONLY ONCE"), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if n := strings.Count(got, "ONLY ONCE"); n != 1 {
		t.Errorf("global instructions injected %d times, want 1:\n%s", n, got)
	}
}

// TestBuildSystemPromptAdvertisesToolFirstReads: the base instruction must state
// which half of the tool set to reach for when inspecting code, and it must name
// the other half's boundary at the same time. "Prefer the tools" alone reads as
// "never touch a shell" and would push the model off `git diff` — there is no
// native git tool — so the test pins both halves: the default (native read
// tools, with the reason that they skip the reviewer and run in-process) and the
// exception (what the tools cannot express).
func TestBuildSystemPromptAdvertisesToolFirstReads(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	lower := strings.ToLower(got)

	// The default, named tool by tool: a rule that names only "the tools" is not
	// actionable.
	for _, tool := range []string{"read", "grep", "find", "ls", "view_image"} {
		if !strings.Contains(lower, tool) {
			t.Errorf("prompt should name %q as a default for inspecting code:\n%s", tool, got)
		}
	}
	if !strings.Contains(lower, "reviewer") {
		t.Errorf("prompt should say why the native read tools are the cheap path (no reviewer):\n%s", got)
	}

	// The exception. `git` matters most: without it the rule is a trap.
	if !strings.Contains(lower, "git diff") {
		t.Errorf("prompt should name git as a read the tools cannot express:\n%s", got)
	}
	if !strings.Contains(lower, "cannot express") {
		t.Errorf("prompt should state the boundary of the tools, not just their preference:\n%s", got)
	}

	// The batching half, and the reason it is phrased as "not inside a batch":
	// narration between calls is what splits a run of reads into singletons.
	if !strings.Contains(lower, "one message") {
		t.Errorf("prompt should tell the model to ask for several files in one message:\n%s", got)
	}
	if !strings.Contains(lower, "narration") {
		t.Errorf("prompt should tell the model not to narrate inside a batch:\n%s", got)
	}
	if !strings.Contains(lower, "before or after") {
		t.Errorf("prompt should keep progress updates legal around a batch, not forbid them:\n%s", got)
	}
}

func TestBuildSystemPromptUsesLiteralGitCPushForAnotherRepository(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	for _, want := range []string{
		"git -C <repo> push",
		"do not use `cd <repo> && git push`",
		"prevents deterministic remote resolution",
		"If any sandboxed git push exits non-zero",
		"do not classify its error text",
		"request one outside-sandbox retry",
		"without rerunning the push",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Git push guidance missing %q:\n%s", want, got)
		}
	}
}

// TestBuildSystemPromptAGENTSOrdering is the acceptance-critical test: with an
// AGENTS.md at the root and at a nested working directory, the root's content
// must appear BEFORE the nested one (general → specific).
func TestBuildSystemPromptAGENTSOrdering(t *testing.T) {
	root := filepath.Clean("/repo")
	mid := filepath.Join(root, "services")
	wd := filepath.Join(mid, "api")

	files := map[string]string{
		filepath.Join(root, agentsFileName): "ROOT CONVENTIONS",
		filepath.Join(mid, agentsFileName):  "SERVICES CONVENTIONS",
		filepath.Join(wd, agentsFileName):   "API CONVENTIONS",
	}
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: wd,
		Root:       root,
		Now:        fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if c, ok := files[path]; ok {
				return []byte(c), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}

	iRoot := strings.Index(got, "ROOT CONVENTIONS")
	iMid := strings.Index(got, "SERVICES CONVENTIONS")
	iAPI := strings.Index(got, "API CONVENTIONS")
	if iRoot < 0 || iMid < 0 || iAPI < 0 {
		t.Fatalf("all three AGENTS.md must be injected, got:\n%s", got)
	}
	if !(iRoot < iMid && iMid < iAPI) {
		t.Errorf("AGENTS.md must be ordered general→specific (root<mid<api), got positions root=%d mid=%d api=%d", iRoot, iMid, iAPI)
	}
}

// TestBuildSystemPromptSkipsMissingIntermediate verifies a missing intermediate
// AGENTS.md is skipped without breaking the ordering of the present ones.
func TestBuildSystemPromptSkipsMissingIntermediate(t *testing.T) {
	root := filepath.Clean("/repo")
	mid := filepath.Join(root, "services")
	wd := filepath.Join(mid, "api")
	files := map[string]string{
		filepath.Join(root, agentsFileName): "ROOT ONLY",
		filepath.Join(wd, agentsFileName):   "API ONLY",
		// no AGENTS.md at mid
	}
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: wd, Root: root, Now: fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if c, ok := files[path]; ok {
				return []byte(c), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	iRoot := strings.Index(got, "ROOT ONLY")
	iAPI := strings.Index(got, "API ONLY")
	if iRoot < 0 || iAPI < 0 || iRoot >= iAPI {
		t.Errorf("present AGENTS.md must stay ordered root<api, got root=%d api=%d in:\n%s", iRoot, iAPI, got)
	}
}

// TestBuildSystemPromptNoRootOnlyWorkingDir verifies that with no Root, only the
// working directory's own AGENTS.md is considered (no ancestor walk).
func TestBuildSystemPromptNoRootOnlyWorkingDir(t *testing.T) {
	wd := filepath.Clean("/repo/services/api")
	ancestor := filepath.Join(filepath.Dir(wd), agentsFileName)
	files := map[string]string{
		filepath.Join(wd, agentsFileName): "WD ONLY",
		ancestor:                          "ANCESTOR (should NOT appear)",
	}
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: wd, Now: fixedTime,
		ReadFile: func(path string) ([]byte, error) {
			if c, ok := files[path]; ok {
				return []byte(c), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.Contains(got, "WD ONLY") {
		t.Errorf("working-dir AGENTS.md must be injected:\n%s", got)
	}
	if strings.Contains(got, "ANCESTOR") {
		t.Errorf("with no Root, ancestor AGENTS.md must not be walked:\n%s", got)
	}
}

// TestBuildSystemPromptReadErrorSurfaces verifies a present-but-unreadable
// AGENTS.md (a non-not-exist I/O error) is reported rather than silently
// dropped.
func TestBuildSystemPromptReadErrorSurfaces(t *testing.T) {
	wd := filepath.Clean("/repo")
	_, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: wd, Now: fixedTime,
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrPermission },
	})
	if err == nil {
		t.Fatal("an unreadable AGENTS.md must surface an error, got nil")
	}
}

// TestBuildSystemPromptBaseInstructionOverride verifies a non-empty
// BaseInstruction replaces the default coding-assistant prompt (mirrors pi's
// --system-prompt) while the environment block still follows it.
func TestBuildSystemPromptBaseInstructionOverride(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		BaseInstruction: "You are a haiku poet.",
		WorkingDir:      "/work/proj",
		Now:             fixedTime,
		ReadFile:        func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.HasPrefix(got, "You are a haiku poet.") {
		t.Errorf("custom base instruction should lead the prompt, got:\n%s", got)
	}
	if strings.Contains(got, DefaultBaseInstruction) {
		t.Errorf("default base instruction must not appear when overridden:\n%s", got)
	}
	if !strings.Contains(got, "Working directory: /work/proj") {
		t.Errorf("environment block must still follow the custom base:\n%s", got)
	}
}

// TestBuildSystemPromptAppendInstructions verifies --append-system-prompt
// entries are layered onto the end of the prompt in order, after the base
// instruction and environment block, with empty entries skipped.
func TestBuildSystemPromptAppendInstructions(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir:         "/work/proj",
		Now:                fixedTime,
		AppendInstructions: []string{"FIRST APPEND", "   ", "SECOND APPEND"},
		ReadFile:           func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	iEnv := strings.Index(got, "Working directory")
	iFirst := strings.Index(got, "FIRST APPEND")
	iSecond := strings.Index(got, "SECOND APPEND")
	if iFirst < 0 || iSecond < 0 {
		t.Fatalf("both appended instructions must be present, got:\n%s", got)
	}
	if !(iEnv < iFirst && iFirst < iSecond) {
		t.Errorf("appends must follow the env block and keep order (env<first<second), got env=%d first=%d second=%d", iEnv, iFirst, iSecond)
	}
}

// TestBuildSystemPromptInjectsSkills verifies the <available_skills> block is
// appended after the base/env/append layers when the read tool is available.
func TestBuildSystemPromptInjectsSkills(t *testing.T) {
	skills := []*Skill{
		{Frontmatter: SkillFrontmatter{Name: "weather", Description: "get weather"}, Path: "/skills/weather.md"},
		{Frontmatter: SkillFrontmatter{Name: "secret", Description: "hidden", DisableModelInvocation: true}, Path: "/skills/secret.md"},
	}
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir:        "/work/proj",
		Now:               fixedTime,
		ReadFile:          func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Skills:            skills,
		ReadToolAvailable: true,
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.Contains(got, "<available_skills>") || !strings.Contains(got, "<name>weather</name>") {
		t.Errorf("skills block must be injected, got:\n%s", got)
	}
	if strings.Contains(got, "secret") {
		t.Errorf("disable-model-invocation skill must not appear, got:\n%s", got)
	}
	iEnv := strings.Index(got, "Working directory")
	iSkills := strings.Index(got, "<available_skills>")
	if !(iEnv < iSkills) {
		t.Errorf("skills block must come after env block, env=%d skills=%d", iEnv, iSkills)
	}
}

// TestBuildSystemPromptNoSkillsWithoutReadTool verifies skills are NOT injected
// when the read tool is unavailable, and that a skill-free prompt is unchanged.
func TestBuildSystemPromptNoSkillsWithoutReadTool(t *testing.T) {
	skills := []*Skill{{Frontmatter: SkillFrontmatter{Name: "weather", Description: "d"}, Path: "/s/weather.md"}}
	withTool, _ := BuildSystemPrompt(PromptConfig{WorkingDir: "/w", Now: fixedTime, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }, Skills: skills, ReadToolAvailable: false})
	if strings.Contains(withTool, "available_skills") {
		t.Errorf("no read tool → no skills block, got:\n%s", withTool)
	}
	// A prompt with no skills at all must equal one with read tool but empty list.
	bare, _ := BuildSystemPrompt(PromptConfig{WorkingDir: "/w", Now: fixedTime, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }})
	withReadNoSkills, _ := BuildSystemPrompt(PromptConfig{WorkingDir: "/w", Now: fixedTime, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }, ReadToolAvailable: true})
	if bare != withReadNoSkills {
		t.Errorf("empty skill list must not alter the prompt even with read tool:\n%q\nvs\n%q", bare, withReadNoSkills)
	}
}

// TestDisableModelInvocationCoexistence verifies the #305 coexistence contract:
// a skill with disable-model-invocation:true is STILL exposed as a /skill-name
// slash command (body expansion + $ARGUMENTS), while being EXCLUDED from the
// <available_skills> prompt injection. The two invocation paths are independent.
func TestDisableModelInvocationCoexistence(t *testing.T) {
	disabled := &Skill{
		Frontmatter: SkillFrontmatter{Name: "secret", Description: "hidden", DisableModelInvocation: true},
		Path:        "/skills/secret.md",
		Body:        "Do the secret thing with $ARGUMENTS.",
	}
	enabled := &Skill{
		Frontmatter: SkillFrontmatter{Name: "weather", Description: "get weather"},
		Path:        "/skills/weather.md",
		Body:        "Report the weather.",
	}
	skills := []*Skill{disabled, enabled}

	// 1. The disabled skill must be excluded from the model-facing prompt block,
	//    while the enabled one appears.
	block := FormatSkillsForPrompt(skills)
	if strings.Contains(block, "secret") {
		t.Errorf("disable-model-invocation skill must not appear in <available_skills>, got:\n%s", block)
	}
	if !strings.Contains(block, "<name>weather</name>") {
		t.Errorf("model-invocable skill must appear in <available_skills>, got:\n%s", block)
	}

	// 2. The disabled skill must still be invocable via its /skill-name command,
	//    with $ARGUMENTS substitution intact (behavior identical to an enabled one).
	cmd := disabled.SlashCommand()
	if cmd.Name != "secret" {
		t.Errorf("disabled skill slash name = %q, want secret", cmd.Name)
	}
	if cmd.Expand == nil {
		t.Fatal("disabled skill must expose a prompt command (Expand != nil)")
	}
	if got := cmd.Expand("now"); got != "Do the secret thing with now." {
		t.Errorf("Expand(now) = %q, want $ARGUMENTS substituted", got)
	}
}

// TestBuildSystemPromptSearchNote pins the environment block's search line for
// both worlds: the tools are ripgrep-backed, so the prompt has to say whether
// this machine can run them at all — otherwise the model discovers it by
// failing, and then still has to guess what to use instead.
func TestBuildSystemPromptSearchNote(t *testing.T) {
	build := func(lookPath func(string) (string, error)) string {
		t.Helper()
		got, err := BuildSystemPrompt(PromptConfig{
			WorkingDir: "/work/proj",
			Now:        fixedTime,
			ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
			LookPath:   lookPath,
		})
		if err != nil {
			t.Fatalf("BuildSystemPrompt: %v", err)
		}
		return got
	}

	withRG := build(func(string) (string, error) { return "/opt/homebrew/bin/rg", nil })
	if !strings.Contains(withRG, "- Search: ripgrep (rg) is installed") {
		t.Errorf("a machine with rg should say so, got:\n%s", withRG)
	}
	if strings.Contains(withRG, "NOT installed") {
		t.Errorf("a machine with rg must not claim otherwise, got:\n%s", withRG)
	}

	withoutRG := build(func(string) (string, error) { return "", os.ErrNotExist })
	if !strings.Contains(withoutRG, "- Search: ripgrep (rg) is NOT installed") {
		t.Errorf("a machine without rg should say so, got:\n%s", withoutRG)
	}
	// The note has to name the fallback, since the tools cannot run there.
	if !strings.Contains(withoutRG, "grep/find") {
		t.Errorf("the missing-rg note should name the grep/find fallback, got:\n%s", withoutRG)
	}
}

// TestCodeSearchGuideCoversMissingRipgrep locks the guide's fallback sentence:
// on a machine without ripgrep the named tools are unavailable, so the only
// workable advice is the shell's own grep/find — and the guide says it rather
// than leaving the model to retry a tool that cannot start.
func TestCodeSearchGuideCoversMissingRipgrep(t *testing.T) {
	for _, want := range []string{
		"When ripgrep is not installed",
		"search from a shell with `grep` and `find`",
		"prefer `rg` when it is installed",
	} {
		if !strings.Contains(codeSearchGuide, want) {
			t.Errorf("guide missing %q:\n%s", want, codeSearchGuide)
		}
	}
}

// TestCodeSearchGuideNamesScopingArgs locks the arguments that keep a scoped
// search inside the tool: a path list, exclude, limit and context. Each is a
// shape a shell pipeline used to be the only answer for, so each has to be
// visible in the guide — a guide that names only the older flags invites the
// pipeline for the newer queries.
func TestCodeSearchGuideNamesScopingArgs(t *testing.T) {
	for _, want := range []string{
		"path (one directory or a list of them)",
		"exclude",
		"limit caps how many matches come back",
		"context shows the lines around each hit",
	} {
		if !strings.Contains(codeSearchGuide, want) {
			t.Errorf("guide missing %q:\n%s", want, codeSearchGuide)
		}
	}
}

// Ordinary workspace reads prefer the native tool; user-directed terminal
// panes and remote-only files retain their own reviewed inspection path.
func TestCodeSearchGuideScopesNativeFileViewing(t *testing.T) {
	for _, want := range []string{
		"For ordinary local workspace reads, use the read tool",
		"offset/limit instead of `cat`, `sed -n`, `head` or `tail`",
		"user-directed terminal pane",
		"multiline mode, and aggregating matches",
	} {
		if !strings.Contains(codeSearchGuide, want) {
			t.Errorf("guide missing %q:\n%s", want, codeSearchGuide)
		}
	}
}

// TestBuildSystemPromptPlanAndTodoShareOneMessage pins the fix for "todo is
// still not the first tool call". The plan guide and the todo guide used to
// contradict each other: the plan guide said to state the approach BEFORE the
// first tool call (which the model read as a round of prose), and the todo guide
// said todo must be the FIRST action and precede that explanation. A model that
// satisfied the earlier guide never reached the later one, so a multi-step task
// opened with narration and the todo call landed after unrelated reads.
//
// The rule is one message with two things in it, in this order: a sentence about
// the approach, then the todo call. Requiring todo to be the first *thing written*
// read as abrupt — a bare list of tasks with no explanation — so it is now the
// first *tool call* rather than the first words of the turn.
func TestBuildSystemPromptPlanAndTodoShareOneMessage(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	for _, want := range []string{
		// The plan sentence and the tool calls are one turn.
		"same message as the first tool calls",
		// Inside that turn, the sentence comes first and todo is the first tool.
		"the sentence comes first",
		"the todo call is the FIRST tool call you make",
		// A bare list is explicitly discouraged.
		"Never send a bare todo list with no sentence",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt is missing %q, so the plan/todo contradiction can return:\n%s", want, got)
		}
	}
	// The old wording that created the conflict must be gone: "before the tool
	// calls ... state" reads as a prose round before any tool runs.
	if strings.Contains(got, "before the tool calls of a non-trivial task, state") {
		t.Error("the plan guide still asks for prose before the first tool call")
	}
}

// TestBuildSystemPromptTodoGuideFollowsPlanGuide keeps the ordering honest: the
// plan guide sets the context, the todo guide states the exception that the
// todo call rides in that same message.
func TestBuildSystemPromptTodoGuideFollowsPlanGuide(t *testing.T) {
	got, err := BuildSystemPrompt(PromptConfig{
		WorkingDir: "/work/proj",
		Now:        fixedTime,
		ReadFile:   func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	plan := strings.Index(got, "Open with the plan")
	todo := strings.Index(got, "the todo call is the FIRST tool call you make")
	if plan < 0 || todo < 0 {
		t.Fatalf("guides missing: plan=%d todo=%d", plan, todo)
	}
	if plan > todo {
		t.Error("the plan guide must come before the todo guide so the todo rule reads as its refinement")
	}
}
