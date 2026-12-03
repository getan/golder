package run

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/runtime"
)

func TestSkillReadMarksOnlyCatalogPathsAndKeepsGate(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv("GOLDER_HOME", t.TempDir())
	m, err := extensions.New(extensions.Options{Cwd: root, IgnoreSources: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	for _, path := range []string{"review/SKILL.md", "review/reference.md", "ordinary/SKILL.md", "manual/SKILL.md"} {
		path := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("Read fixture instructions\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.SetSkills([]*runtime.Skill{
		{Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review changes"}, Path: filepath.Join(root, "review", "SKILL.md")},
		{Frontmatter: runtime.SkillFrontmatter{Name: "manual", DisableModelInvocation: true}, Path: filepath.Join(root, "manual", "SKILL.md")},
		{Frontmatter: runtime.SkillFrontmatter{Name: "missing", Description: "test failed read"}, Path: filepath.Join(root, "missing", "SKILL.md")},
	}, false)
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(&agenttool.ReadTool{Root: root}); err != nil {
		t.Fatal(err)
	}
	cfg := runtime.RunConfig{Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}}}
	InstallExtensions(&cfg, m, runtime.PromptInputs{WorkingDir: root})
	ac := &agentcore.AgentContext{}
	cfg.SyncTools(ctx, ac)
	for _, tc := range []struct {
		path, name string
		failed     bool
	}{
		{filepath.Join(root, "review", "SKILL.md"), "review", false},
		{"review/SKILL.md", "review", false},
		{"review/reference.md", "", false},
		{"ordinary/SKILL.md", "", false},
		{"manual/SKILL.md", "", false},
		{"missing/SKILL.md", "missing", true},
	} {
		arg, _ := json.Marshal(map[string]string{"path": tc.path})
		calls := []agentcore.AgentToolCall{{ID: "read-1", Name: "read", Arguments: arg}}
		var event agentcore.ToolExecutionEndEvent
		results, _ := agenttool.ExecuteToolCalls(ctx, cfg.Batch, calls, func(_ context.Context, ev agentcore.AgentEvent) error {
			if end, ok := ev.(agentcore.ToolExecutionEndEvent); ok {
				event = end
			}
			return nil
		})
		if got := agentcore.SkillNameFromDetails(results[0].Details); got != tc.name || results[0].IsError != tc.failed ||
			agentcore.SkillNameFromDetails(event.Result.Details) != tc.name || event.IsError != tc.failed {
			t.Fatalf("%s: result=%+v event=%+v, want skill %q and error=%v", tc.path, results[0], event, tc.name, tc.failed)
		}
	}
	call := agentcore.AgentToolCall{ID: "denied", Name: "read", Arguments: json.RawMessage(`{"path":"review/SKILL.md"}`)}
	cfg.Batch.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		return &agentcore.BeforeToolCallDecision{Block: true}
	}
	results, _ := agenttool.ExecuteToolCalls(ctx, cfg.Batch, []agentcore.AgentToolCall{call}, nil)
	if !results[0].IsError || agentcore.SkillNameFromDetails(results[0].Details) != "review" || strings.Contains(agentcore.ContentToText(results[0].Content), "fixture instructions") {
		t.Fatalf("Skill read ignored the gate or lost its failure: %+v", results[0])
	}
	if !m.SetSkillEnabled("review", false) {
		t.Fatal("could not disable test Skill")
	}
	cfg.SyncTools(ctx, ac)
	if got := cfg.Batch.SkillReadName(call.Arguments); got != "" {
		t.Fatalf("disabled Skill remains labeled: %q", got)
	}
}
