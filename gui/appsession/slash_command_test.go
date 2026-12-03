package appsession

import (
	"context"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runtime"
)

func TestSlashPromptExpandsArgumentsAndStartsRun(t *testing.T) {
	c, p := newSteeringController(t)
	c.slash.AddUser(runtime.SlashCommand{Name: "greet", Expand: func(args string) string { return "hello " + args }})
	if _, err := c.RunAction(context.Background(), "greet", "alice bob"); err != nil {
		t.Fatal(err)
	}
	request := waitSteeringRequest(t, p)
	if len(request) != 1 || request[0] != "user:hello alice bob" {
		t.Fatalf("slash prompt = %v", request)
	}
	close(p.releases[0])
	waitSteeringEvent(t, c, EventRunEnd, "")
}

func TestManualSkillCardKeepsCommandAndReplays(t *testing.T) {
	c, p := newSteeringController(t)
	skill := &runtime.Skill{Frontmatter: runtime.SkillFrontmatter{Name: "review"}, Body: "Review this: $ARGUMENTS"}
	c.slash.AddSkill(skill.SlashCommand())
	if _, err := c.RunAction(context.Background(), "review", "my change"); err != nil {
		t.Fatal(err)
	}
	request := waitSteeringRequest(t, p)
	if len(request) != 1 || request[0] != "user:Review this: my change" {
		t.Fatalf("provider request = %v, want expanded Skill prompt", request)
	}
	check := func(items []Item) {
		t.Helper()
		if len(items) < 2 || items[0].Kind != ItemUser || items[0].Text != "/review my change" ||
			items[1].Kind != ItemTool || items[1].Tool.SkillName() != "review" || !items[1].Done {
			t.Fatalf("want invocation followed by a completed Skill row, got %+v", items)
		}
	}
	check(c.Snapshot().Items)
	close(p.releases[0])
	waitSteeringEvent(t, c, EventRunEnd, "")
	_, history, err := c.store.Load(c.Snapshot().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	replay := &Controller{index: make(map[string]int)}
	replay.seed(history)
	check(replay.items)
	if got := agentcore.ContentToText(history[0].(agentcore.UserMessage).Content); got != "Review this: my change" {
		t.Fatalf("restored provider prompt = %q", got)
	}
}
