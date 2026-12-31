package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmBoardGroupsTasksAndGeneral(t *testing.T) {
	now := time.Now()
	root := manager.Task{
		ID: "task-root", Goal: "Verify Swarm behavior", Status: manager.TaskDone,
		WorkerName: "focus-probe", Attempt: 1, Assignee: "w1",
		CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-time.Hour),
	}
	follow := manager.Task{
		ID: "task-follow", Goal: "[Swarm scheduled task s1; originating task task-root]\nFollow-up: recheck",
		Status: manager.TaskDone, WorkerName: "focus-probe", Attempt: 1, Assignee: "w1",
		CreatedAt: now.Add(-30 * time.Minute), UpdatedAt: now.Add(-20 * time.Minute),
	}
	other := manager.Task{
		ID: "task-other", Goal: "Clean manual Plan", Status: manager.TaskDone,
		WorkerName: "live-plan-probe", Attempt: 1, Assignee: "w2",
		CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute),
	}
	m := NewModel(Options{})
	m.width, m.height = 120, 50
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{
		Tasks:   []manager.Task{root, follow, other},
		Workers: []manager.WorkerView{{ID: "w1", Name: "focus-probe"}, {ID: "w2", Name: "live-plan-probe"}},
		Board: []manager.BoardPost{
			{Seq: 1, Author: "system", Kind: "system", Text: "Created task task-root", TaskID: root.ID, GroupID: root.ID, TaskGoalSnapshot: root.Goal},
			{Seq: 2, Author: "focus-probe", Text: "worker note", TaskID: root.ID, GroupID: root.ID, TaskGoalSnapshot: root.Goal},
			{Seq: 3, Author: "coordinator", Text: "coord note", TaskID: root.ID, GroupID: root.ID, TaskGoalSnapshot: root.Goal},
			{Seq: 4, Author: "focus-probe", Text: "follow note", TaskID: follow.ID, GroupID: root.ID, TaskGoalSnapshot: root.Goal},
			{Seq: 5, Author: "live-plan-probe", Text: "other note", TaskID: other.ID, GroupID: other.ID, TaskGoalSnapshot: other.Goal},
			{Seq: 6, Author: "monitor", Kind: "watchdog", Text: "watchdog note"},
			{Seq: 7, Author: "you", Text: "general note"},
		},
	}}

	groups := m.swarmBoardRenderedGroups(120)
	if len(groups) != 3 {
		t.Fatalf("board groups = %d, want 3", len(groups))
	}
	if groups[0].key != "" || groups[1].key != root.ID || groups[2].key != other.ID {
		t.Fatalf("group keys/order = %q, %q, %q", groups[0].key, groups[1].key, groups[2].key)
	}
	if len(groups[0].posts) != 2 || len(groups[1].posts) != 4 || len(groups[2].posts) != 1 {
		t.Fatalf("group post counts = %d, %d, %d", len(groups[0].posts), len(groups[1].posts), len(groups[2].posts))
	}
	for i, wantSeq := range []uint64{1, 2, 3, 4} {
		if groups[1].posts[i].post.Seq != wantSeq {
			t.Fatalf("big task block post %d seq = %d, want %d", i, groups[1].posts[i].post.Seq, wantSeq)
		}
	}
	headerRoot := ansi.Strip(strings.Join(groups[1].header, "\n"))
	for _, want := range []string{"Verify Swarm behavior", root.ID, "2 task(s)", "2 done"} {
		if !strings.Contains(headerRoot, want) {
			t.Fatalf("big task header missing %q: %q", want, headerRoot)
		}
	}
	headerOther := ansi.Strip(strings.Join(groups[2].header, "\n"))
	if !strings.Contains(headerOther, "Clean manual Plan") || !strings.Contains(headerOther, other.ID) ||
		!strings.Contains(headerOther, "1 task(s)") {
		t.Fatalf("second big task header = %q", headerOther)
	}
	headerGeneral := ansi.Strip(strings.Join(groups[0].header, "\n"))
	if !strings.Contains(headerGeneral, "Swarm / General") || !strings.Contains(headerGeneral, "2 post(s)") {
		t.Fatalf("general section header = %q", headerGeneral)
	}

	board := ansi.Strip(m.swarmBoardView(120))
	iGeneral := strings.Index(board, "▾ Swarm / General")
	iRoot := strings.Index(board, "▾ Verify Swarm behavior")
	iOther := strings.Index(board, "▾ Clean manual Plan")
	if iGeneral < 0 || iRoot <= iGeneral || iOther <= iRoot {
		t.Fatalf("General must be separate and big tasks ordered older -> newer:\n%s", board)
	}
	rootBlock := board[iRoot:iOther]
	for _, want := range []string{"#1 system", "#2 focus-probe", "#3 coordinator", "#4 focus-probe"} {
		if !strings.Contains(rootBlock, want) {
			t.Fatalf("big task block missing contiguous lifecycle/note %q:\n%s", want, rootBlock)
		}
	}
	if strings.Contains(rootBlock, "watchdog note") || strings.Contains(rootBlock, "general note") {
		t.Fatalf("General content leaked into the big task block:\n%s", rootBlock)
	}
}

func TestSwarmBoardLongPostCollapsesAndExpands(t *testing.T) {
	m := NewModel(Options{})
	m.width, m.height = 46, 80
	m.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	text := strings.Repeat("长消息", 200) + " tail-marker"
	m.swarm = swarmPanel{open: true, tab: "board", view: manager.WorkspaceView{
		Tasks: []manager.Task{{ID: "t-long", Goal: "Long task", Status: manager.TaskRunning, WorkerName: "writer", Attempt: 1, Assignee: "w"}},
		Board: []manager.BoardPost{{
			Seq: 1, Author: "api", Text: text, TaskID: "t-long", GroupID: "t-long", TaskGoalSnapshot: "Long task",
		}},
	}}

	groups := m.swarmBoardRenderedGroups(46)
	if len(groups) != 1 || len(groups[0].posts) != 1 {
		t.Fatalf("rendered groups = %+v", groups)
	}
	post := groups[0].posts[0]
	if !post.collapsed || post.hidden <= 0 || len(post.lines) != swarmBoardCollapsedLines+1 {
		t.Fatalf("collapsed post = collapsed=%v hidden=%d lines=%d", post.collapsed, post.hidden, len(post.lines))
	}
	collapsed := ansi.Strip(strings.Join(post.lines, "\n"))
	if !strings.Contains(collapsed, "e expand #1") || strings.Contains(collapsed, "tail-marker") {
		t.Fatalf("collapsed post should hide the tail:\n%s", collapsed)
	}

	m.swarmKey("e")
	groups = m.swarmBoardRenderedGroups(46)
	post = groups[0].posts[0]
	if post.collapsed || post.hidden != 0 || len(post.lines) <= 24 {
		t.Fatalf("expanded post = collapsed=%v hidden=%d lines=%d", post.collapsed, post.hidden, len(post.lines))
	}
	expanded := ansi.Strip(strings.Join(post.lines, "\n"))
	if !strings.Contains(expanded, "tail-marker") || !strings.Contains(expanded, "e collapse #1") {
		t.Fatalf("expanded post lost long content:\n%s", expanded)
	}
	for _, line := range strings.Split(ansi.Strip(m.swarmBoardView(46)), "\n") {
		if ansi.StringWidth(line) > 46 {
			t.Fatalf("expanded board line exceeds width 46 (%d): %q", ansi.StringWidth(line), line)
		}
	}

	m.swarmKey("e")
	post = m.swarmBoardRenderedGroups(46)[0].posts[0]
	if !post.collapsed || post.hidden <= 0 {
		t.Fatalf("second e did not collapse the post: %+v", post)
	}
}

func TestSwarmBoardPostTargetsCurrentOrGeneral(t *testing.T) {
	ctx := t.Context()
	c := newTestSwarm(t, &swarmTestBackend{})
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}
	c.updateLaunch(launch, nil)
	worker, err := c.core.CreateWorker(ctx, manager.CreateWorkerRequest{Name: "worker", Project: c.project, Template: "read-only", Launch: &launch})
	if err != nil {
		t.Fatal(err)
	}
	task, err := c.core.CreateTask(ctx, manager.CreateTaskRequest{Goal: "verify board targets", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := c.core.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{})
	m.width, m.height = 110, 30
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "board", view: c.scheduleView()}

	m.swarmKey("p")
	got := ansi.Strip(m.swarmBoardView(110))
	if !strings.Contains(got, "To · task "+assigned.ID) || !strings.Contains(got, "Ctrl+G target") {
		t.Fatalf("default post target not current task:\n%s", got)
	}
	m.swarmKey("ctrl+g")
	got = ansi.Strip(m.swarmBoardView(110))
	if !strings.Contains(got, "To · Swarm / General") {
		t.Fatalf("Ctrl+G did not switch to General:\n%s", got)
	}
	for _, ch := range "global note" {
		key := string(ch)
		if ch == ' ' {
			key = "space"
		}
		if handled, _ := m.swarmKey(key); !handled {
			t.Fatalf("key %q was not consumed while posting", key)
		}
	}
	_, cmd := m.swarmKey("enter")
	if cmd == nil {
		t.Fatal("enter did not submit General board post")
	}
	msg, ok := cmd().(swarmBoardPostedMsg)
	if !ok || msg.err != nil {
		t.Fatalf("General post command = %#v", msg)
	}
	if msg.post.TaskID != "" || msg.post.GroupID != "" || manager.BoardPostGroupKey(msg.post) != "" {
		t.Fatalf("General post attribution = %+v", msg.post)
	}
	next, _ := m.finishSwarmBoardPost(msg)
	m = next.(Model)

	m.swarmKey("p")
	for _, ch := range "task note" {
		key := string(ch)
		if ch == ' ' {
			key = "space"
		}
		m.swarmKey(key)
	}
	_, cmd = m.swarmKey("enter")
	if cmd == nil {
		t.Fatal("enter did not submit current-task board post")
	}
	msg, ok = cmd().(swarmBoardPostedMsg)
	if !ok || msg.err != nil {
		t.Fatalf("current task post command = %#v", msg)
	}
	if msg.post.TaskID != assigned.ID || msg.post.GroupID != assigned.ID || msg.post.TaskGoalSnapshot != assigned.Goal {
		t.Fatalf("current-task post attribution = %+v", msg.post)
	}
	if msg.post.BigTaskID != assigned.BigTaskID || msg.post.BigTaskGoalSnapshot != assigned.BigTaskGoal {
		t.Fatalf("current-task post big task attribution = %+v, want %s", msg.post, assigned.BigTaskID)
	}

	empty := NewModel(Options{})
	empty.width, empty.height = 80, 20
	empty.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	empty.swarm = swarmPanel{open: true, tab: "board"}
	empty.swarmKey("p")
	if got := ansi.Strip(empty.swarmBoardView(80)); !strings.Contains(got, "To · Swarm / General") {
		t.Fatalf("no-current-task post target = %s", got)
	}
}

func TestSwarmBoardReadFiltersAndLabels(t *testing.T) {
	ctx := t.Context()
	c := newTestSwarm(t, &swarmTestBackend{})
	root, err := c.core.CreateTask(ctx, manager.CreateTaskRequest{Goal: "Root goal", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.core.CreateTask(ctx, manager.CreateTaskRequest{Goal: "Other goal", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []manager.BoardRequest{
		{Author: "coordinator", Text: "root note", Kind: "post", TaskID: root.ID},
		{Author: "coordinator", Text: "other note", Kind: "post", TaskID: other.ID},
		{Author: "coordinator", Text: "general note", Kind: "post", TaskID: "general"},
	} {
		if _, _, _, err := c.core.BoardPost(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	read := func(payload map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		value, err := c.CallSwarm(ctx, json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		out, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("board_read response = %#v", value)
		}
		return out
	}

	out := read(map[string]any{"action": "board_read", "taskId": root.ID})
	text, _ := out["text"].(string)
	for _, want := range []string{"task " + root.ID, "group " + root.ID, "goal Root goal", "root note"} {
		if !strings.Contains(text, want) {
			t.Fatalf("taskId-filtered board_read missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "other note") || strings.Contains(text, "general note") {
		t.Fatalf("taskId-filtered board_read leaked other posts:\n%s", text)
	}
	posts, ok := out["posts"].([]manager.BoardPost)
	if !ok || len(posts) == 0 {
		t.Fatalf("board_read structured posts = %#v", out["posts"])
	}
	for _, post := range posts {
		if post.TaskID != root.ID || post.GroupID != root.ID || post.TaskGoalSnapshot != root.Goal {
			t.Fatalf("board_read post lost attribution: %+v", post)
		}
	}

	out = read(map[string]any{"action": "board_read", "group": "general"})
	text, _ = out["text"].(string)
	if !strings.Contains(text, "group Swarm/General") || !strings.Contains(text, "general note") {
		t.Fatalf("group=general board_read missing General post:\n%s", text)
	}
	if strings.Contains(text, "root note") || strings.Contains(text, "other note") {
		t.Fatalf("group=general board_read leaked task posts:\n%s", text)
	}
}

func TestSwarmBoardScrollMarksMentionByGroupRows(t *testing.T) {
	ctx := t.Context()
	c := newTestSwarm(t, &swarmTestBackend{})
	oldGroup, err := c.core.CreateTask(ctx, manager.CreateTaskRequest{Goal: "Old group", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	newGroup, err := c.core.CreateTask(ctx, manager.CreateTaskRequest{Goal: "New group", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.core.BoardPost(ctx, manager.BoardRequest{
		Author: "api", Text: "@you old mention", Kind: "post", TaskID: oldGroup.ID,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, _, _, err := c.core.BoardPost(ctx, manager.BoardRequest{
			Author: "api", Text: "new group note", Kind: "post", TaskID: newGroup.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(Options{})
	m.width, m.height = 80, 12
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}
	m.setSwarmTab("board")
	if unread := c.core.BoardUnread("you"); len(unread) != 1 {
		t.Fatalf("off-screen grouped mention was marked read: %+v", unread)
	}
	m.swarmKey("home")
	if unread := c.core.BoardUnread("you"); len(unread) != 0 {
		t.Fatalf("mention in top group was not marked read after scroll: %+v", unread)
	}
}
