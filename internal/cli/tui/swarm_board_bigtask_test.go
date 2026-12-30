package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmBoardBigTaskGoalWrapsWithoutTruncation(t *testing.T) {
	now := time.Now()
	bigGoal := "Verify full big task goal wrapping " + strings.Repeat("segment ", 25) + "big-goal-end"
	task := manager.Task{
		ID: "task-1", BigTaskID: "big-1", BigTaskGoal: bigGoal, Goal: "child goal",
		Status: manager.TaskDone, CreatedAt: now, UpdatedAt: now,
	}
	m := NewModel(Options{})
	m.width, m.height = 46, 90
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{
		Tasks: []manager.Task{task},
		Board: []manager.BoardPost{
			{Seq: 1, Author: "coordinator", Kind: "system", Text: "Created task task-1", TaskID: task.ID, GroupID: task.ID, BigTaskID: "big-1", BigTaskGoalSnapshot: bigGoal, TaskGoalSnapshot: "child goal"},
			{Seq: 2, Author: "coordinator", Text: "big task note", TaskID: task.ID, GroupID: task.ID, BigTaskID: "big-1", BigTaskGoalSnapshot: bigGoal, TaskGoalSnapshot: "child goal"},
		},
	}}
	groups := m.swarmBoardRenderedGroups(46)
	if len(groups) != 1 || groups[0].key != "big-1" || len(groups[0].posts) != 2 {
		t.Fatalf("big task groups = %+v", groups)
	}
	header := ansi.Strip(strings.Join(groups[0].header, "\n"))
	for _, want := range []string{"Verify full big task goal", "big-goal-end", "big-1", "1 task(s)", "1 done"} {
		if !strings.Contains(header, want) {
			t.Fatalf("big task header missing %q:\n%s", want, header)
		}
	}
	if strings.Contains(header, "…") {
		t.Fatalf("big task header contains an ellipsis:\n%s", header)
	}
	headerLines := strings.Split(header, "\n")
	if len(headerLines) < 4 {
		t.Fatalf("big task goal did not wrap:\n%s", header)
	}
	for _, line := range headerLines {
		if width := ansi.StringWidth(line); width > 46 {
			t.Fatalf("big task header line exceeds width 46 (%d): %q", width, line)
		}
	}
	board := ansi.Strip(m.swarmBoardView(46))
	if i, j := strings.Index(board, "#1 coordinator"), strings.Index(board, "#2 coordinator"); i < 0 || j <= i {
		t.Fatalf("big task lifecycle and note not in one contiguous block:\n%s", board)
	}
	if strings.Contains(board, "Swarm / General") {
		t.Fatalf("big task block unexpectedly produced a General section:\n%s", board)
	}
}

func TestSwarmBoardFilterBarAllCurrentAndGeneral(t *testing.T) {
	now := time.Now()
	taskA := manager.Task{ID: "task-a", BigTaskID: "big-a", BigTaskGoal: "Current big goal", Goal: "Current big goal", Status: manager.TaskRunning, CreatedAt: now, UpdatedAt: now}
	taskB := manager.Task{ID: "task-b", BigTaskID: "big-b", BigTaskGoal: "Older big goal", Goal: "Older big goal", Status: manager.TaskDone, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 100, 30
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{
		Tasks: []manager.Task{taskA, taskB},
		Board: []manager.BoardPost{
			{Seq: 1, Author: "coordinator", Text: "big-a first", TaskID: taskA.ID, GroupID: taskA.ID, BigTaskID: taskA.BigTaskID, BigTaskGoalSnapshot: taskA.BigTaskGoal},
			{Seq: 2, Author: "coordinator", Text: "big-a second", TaskID: taskA.ID, GroupID: taskA.ID, BigTaskID: taskA.BigTaskID, BigTaskGoalSnapshot: taskA.BigTaskGoal},
			{Seq: 3, Author: "coordinator", Text: "big-b note", TaskID: taskB.ID, GroupID: taskB.ID, BigTaskID: taskB.BigTaskID, BigTaskGoalSnapshot: taskB.BigTaskGoal},
			{Seq: 4, Author: "you", Text: "general old"},
			{Seq: 5, Author: "monitor", Kind: "watchdog", Text: "general newest watchdog"},
		},
	}}
	groups := m.swarmBoardRenderedGroups(100)
	if len(groups) != 3 || groups[0].key != "" || groups[1].key != "big-a" || groups[2].key != "big-b" {
		t.Fatalf("All groups = %+v, want General then big-a then big-b", groups)
	}
	allView := ansi.Strip(m.swarmBoardView(100))
	if !strings.Contains(allView, "Filter · All · Current big task · General · f switch") {
		t.Fatalf("filter bar missing All state:\n%s", allView)
	}

	m.swarmKey("f")
	groups = m.swarmBoardRenderedGroups(100)
	if len(groups) != 1 || groups[0].key != "big-a" {
		t.Fatalf("Current big task groups = %+v", groups)
	}
	currentView := ansi.Strip(m.swarmBoardView(100))
	if strings.Contains(currentView, "big-b note") || strings.Contains(currentView, "general newest watchdog") {
		t.Fatalf("Current big task filter leaked other content:\n%s", currentView)
	}

	m.swarmKey("f")
	groups = m.swarmBoardRenderedGroups(100)
	if len(groups) != 1 || groups[0].key != "" {
		t.Fatalf("General groups = %+v", groups)
	}
	generalView := ansi.Strip(m.swarmBoardView(100))
	if !strings.Contains(generalView, "general newest watchdog") || strings.Contains(generalView, "big-a first") {
		t.Fatalf("General filter view:\n%s", generalView)
	}

	m.swarmKey("f")
	if filter := m.swarm.boardFilter; filter != "" {
		t.Fatalf("third f did not return to All: %q", filter)
	}
}

func TestSwarmBoardReadBigTaskFilterAndLabels(t *testing.T) {
	ctx := t.Context()
	c := newTestSwarm(t, &swarmTestBackend{})
	run1 := manager.WithCoordinatorRun(ctx, "run-big-ui-1")
	first, err := c.core.CreateTask(run1, manager.CreateTaskRequest{Goal: "Big UI goal", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.core.CreateTask(run1, manager.CreateTaskRequest{Goal: "Child UI task", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	run2 := manager.WithCoordinatorRun(ctx, "run-big-ui-2")
	other, err := c.core.CreateTask(run2, manager.CreateTaskRequest{Goal: "Other UI goal", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []manager.BoardRequest{
		{Author: "coordinator", Text: "first note", Kind: "post", TaskID: first.ID},
		{Author: "coordinator", Text: "second note", Kind: "post", TaskID: second.ID},
		{Author: "coordinator", Text: "other note", Kind: "post", TaskID: other.ID},
	} {
		if _, _, _, err := c.core.BoardPost(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{"action": "board_read", "bigTaskId": first.BigTaskID})
	value, err := c.CallSwarm(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("board_read response = %#v", value)
	}
	text, _ := out["text"].(string)
	if !strings.Contains(text, "bigTask "+first.BigTaskID) || !strings.Contains(text, "goal Big UI goal") ||
		!strings.Contains(text, "first note") || !strings.Contains(text, "second note") ||
		strings.Contains(text, "other note") {
		t.Fatalf("bigTaskId board_read text:\n%s", text)
	}
}
