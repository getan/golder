package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runtime"
)

func TestSkillReadPromotesCardInPlace(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 35})
	for i, path := range []string{"a.go", "skills/review/SKILL.md", "docs/SKILL.md"} {
		id := []string{"a", "skill", "b"}[i]
		m = apply(t, m, toolAnnounceMsg{id: id, name: "read", input: map[string]any{"path": path}})
	}
	m = apply(t, m, toolEndMsg{id: "a", name: "read", ok: true})
	m = apply(t, m, toolEndMsg{id: "b", name: "read", ok: true})
	m = apply(t, m, toolEndMsg{id: "skill", name: "read", ok: true, result: "private instructions", details: map[string]any{"skillName": "review"}})
	if got := m.transcript.groupOf(m.toolCards["skill"]); got != nil {
		t.Fatal("Skill stayed in Explore")
	}
	view := stripANSI(strings.Join(m.transcript.contentLines(), "\n"))
	a, skill, b := strings.Index(view, "Read a.go"), strings.Index(view, "• Loaded Skill review"), strings.Index(view, "Read docs/SKILL.md")
	if a < 0 || skill <= a || b <= skill || strings.Contains(view, "private instructions") {
		t.Fatalf("expected an inline, collapsed Skill between the ordinary reads:\n%s", view)
	}
	for _, state := range []cardState{cardSuccess, cardWarn} {
		marked := toolCard{skillName: "review", state: state}
		ran := toolCard{name: "bash", state: state}
		prefix := strings.SplitN(ran.renderHeadline(m.theme, 100), " ", 2)[0] + " "
		if !strings.HasPrefix(marked.renderHeadline(m.theme, 100), prefix) {
			t.Fatalf("Skill status bullet or indent differs from Ran (state %v)", state)
		}
	}
	m = apply(t, m, toolEndMsg{id: "denied", name: "read", ok: false, result: "read denied", details: map[string]any{"skillName": "review"}})
	view = stripANSI(strings.Join(m.transcript.contentLines(), "\n"))
	if !strings.Contains(view, "• Failed to load Skill review") || !strings.Contains(view, "read denied") {
		t.Fatalf("missing failure and diagnostics:\n%s", view)
	}
}

func TestManualSkillCardAndReplay(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 35})
	skill := &runtime.Skill{Frontmatter: runtime.SkillFrontmatter{Name: "review"}, Body: "Private instructions: $ARGUMENTS"}
	m.slash.AddSkill(skill.SlashCommand())
	var user agentcore.UserMessage
	m.startRunFn = func(prompt string, invocation *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		if prompt != "Private instructions: change" || invocation == nil || invocation.Command != "/review change" {
			t.Fatalf("prompt = %q, invocation = %+v", prompt, invocation)
		}
		user = agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(prompt)})
		user.Skill = invocation
		return make(chan tea.Msg, 1), nil
	}
	next, _ := m.runSlash("/review change")
	m = apply(t, next.(Model), skillLoadedMsg{name: "review"})
	check := func(tr transcript) {
		t.Helper()
		view := stripANSI(strings.Join(tr.contentLines(), "\n"))
		if !strings.Contains(view, "/review change") || strings.Count(view, "• Loaded Skill review") != 1 || strings.Contains(view, "Private instructions") {
			t.Fatalf("expected command and a single Skill card, no prompt body:\n%s", view)
		}
	}
	check(m.transcript)
	call := agentcore.NewToolCallContent("read-skill", "read", json.RawMessage(`{"path":"/skills/lint/SKILL.md"}`))
	history := agentcore.MessageList{user,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{call}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: call.Name, Details: map[string]any{"skillName": "lint"}},
	}
	persisted, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	var replay agentcore.MessageList
	if err := json.Unmarshal(persisted, &replay); err != nil {
		t.Fatal(err)
	}
	tr := newTranscript(DefaultTheme())
	tr.setSize(100, 35)
	seedTranscript(&tr, replay)
	check(tr)
	if !strings.Contains(stripANSI(strings.Join(tr.contentLines(), "\n")), "• Loaded Skill lint") || tr.blocks[len(tr.blocks)-1].group != nil {
		t.Fatal("replayed automatic Skill was not standalone")
	}
}
