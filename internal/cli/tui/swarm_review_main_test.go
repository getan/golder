package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
)

func reviewableSwarm(t *testing.T) (*swarmController, manager.Task) {
	t.Helper()
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"reviewer","goal":"inspect the parser","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	_, err := c.core.AddEvidence(t.Context(), manager.EvidenceRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
		Evidence: manager.Evidence{Kind: "summary", Summary: "Parser inspected; tests passed", Source: "agent", Redacted: true}})
	if err != nil {
		t.Fatal(err)
	}
	task, err = c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	return c, task
}

func TestSwarmMainScreenReviewShowsEvidenceAndNeedsConfirmation(t *testing.T) {
	c, task := reviewableSwarm(t)
	m := NewModel(Options{})
	m.session, m.width, m.height, m.running = &runSession{swarm: c}, 100, 24, true
	m.swarm.view = c.core.View(time.Now())
	m.input.SetValue("keep draft")
	if strip := ansi.Strip(strings.Join(m.swarmLines(100), "\n")); !strings.Contains(strip, "F6 review") {
		t.Fatalf("no main-screen review affordance: %s", strip)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF6})
	view := ansi.Strip(m.swarmReviewView(100))
	for _, text := range []string{task.ID, "reviewer", "inspect the parser", "Parser inspected; tests passed", "does not grant tool permissions"} {
		if !strings.Contains(view, text) {
			t.Fatalf("review missing %q: %s", text, view)
		}
	}
	if m.swarm.open || m.input.Value() != "keep draft" || !m.running {
		t.Fatal("review displaced the main run or draft")
	}
	if _, cmd := m.swarmKey("y"); cmd != nil {
		t.Fatal("unselected verdict was approved")
	}
	m.swarmKey("a")
	_, cmd := m.swarmKey("y")
	if cmd == nil {
		t.Fatal("confirmation did not start review")
	}
	result := cmd().(swarmReviewedMsg)
	if result.err != nil {
		t.Fatal(result.err)
	}
	latest, _ := c.core.Task(task.ID)
	if latest.Status != manager.TaskDone {
		t.Fatalf("review status = %s", latest.Status)
	}
}

func TestSwarmReviewRejectsChangedEvidence(t *testing.T) {
	c, task := reviewableSwarm(t)
	m := NewModel(Options{})
	m.session, m.width, m.height = &runSession{swarm: c}, 100, 24
	m.swarm.view = c.core.View(time.Now())
	m.openNextSwarmReview()
	m.swarmKey("a")
	_, err := c.core.AddEvidence(t.Context(), manager.EvidenceRequest{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
		Evidence: manager.Evidence{Kind: "summary", Summary: "new evidence", Redacted: true}})
	if err != nil {
		t.Fatal(err)
	}
	_, cmd := m.swarmKey("y")
	if result := cmd().(swarmReviewedMsg); result.err == nil || !strings.Contains(result.err.Error(), "changed") {
		t.Fatalf("stale evidence accepted: %+v", result)
	}
	latest, _ := c.core.Task(task.ID)
	if latest.Status != manager.TaskReview {
		t.Fatalf("stale review changed task to %s", latest.Status)
	}
}

func TestSwarmStatusAndUsageUseSameProjection(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.session, m.width, m.height = &runSession{swarm: c}, 120, 30
	usage := agentcore.TokenTotals{InputTokens: 1200, OutputTokens: 40, Responses: 2, MissingResponses: 1}
	m.swarm = swarmPanel{selected: "w", view: manager.WorkspaceView{TotalUsage: usage, Workers: []manager.WorkerView{{
		ID: "w", Name: "writer", Status: manager.WorkerIdle, TaskStatus: manager.TaskDone, Step: "Thinking", TotalUsage: usage,
	}}}}
	strip := ansi.Strip(strings.Join(m.swarmLines(120), "\n"))
	tree := ansi.Strip(m.swarmView())
	if !strings.Contains(strip, "writer · done") || !strings.Contains(tree, "writer  ·  done") || strings.Contains(strip, "Thinking") {
		t.Fatalf("inconsistent settled state: strip=%q tree=%q", strip, tree)
	}
	if !strings.Contains(tree, "↑1.2k ↓40 (partial)") || !strings.Contains(tree, "all recorded attempts") {
		t.Fatalf("missing worker usage: %s", tree)
	}
}

func TestSubagentCompletedCardRetainsProviderUsage(t *testing.T) {
	card := &toolCard{name: "task"}
	card.complete(true, "done", map[string]any{"subagentUsage": agentcore.TokenTotals{InputTokens: 1234, OutputTokens: 56, Responses: 1}})
	view := ansi.Strip(card.render(DefaultTheme(), 100))
	if !strings.Contains(view, "Subagent tokens") || !strings.Contains(view, "↑1.2k ↓56") {
		t.Fatalf("missing subagent usage: %s", view)
	}
}
