package manager

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func boardPostByText(t *testing.T, posts []BoardPost, text string) BoardPost {
	t.Helper()
	for _, post := range posts {
		if post.Text == text {
			return post
		}
	}
	t.Fatalf("board post %q not found in %+v", text, posts)
	return BoardPost{}
}

func TestBoardPostAutoTaskAttributionAndGroups(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "Verify newest task focus", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}

	for _, req := range []BoardRequest{
		{Author: "coordinator", Text: "coordinator note", Kind: "post"},
		{Author: "you", Text: "user note", Kind: "post"},
	} {
		post, _, _, err := m.BoardPost(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if post.TaskID != assigned.ID || post.Attempt != assigned.Attempt ||
			post.GroupID != assigned.ID || post.TaskGoalSnapshot != assigned.Goal {
			t.Fatalf("%s post attribution = %+v, want task %s", req.Author, post, assigned.ID)
		}
	}

	for _, req := range []BoardRequest{
		{Author: "coordinator", Text: "global coordinator", Kind: "post", TaskID: "general"},
		{Author: "you", Text: "global user", Kind: "post", TaskID: "swarm"},
		{Author: "monitor", Text: "watchdog alert", Kind: "watchdog", TaskID: assigned.ID},
		{Author: "system", Text: "global system", Kind: "system"},
	} {
		post, _, _, err := m.BoardPost(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if post.TaskID != "" || post.GroupID != "" || post.BigTaskID != "" ||
			BoardPostGroupKey(post) != "" || BoardPostBigTaskKey(post) != "" {
			t.Fatalf("%s/%s should be General: %+v", req.Author, req.Kind, post)
		}
	}

	systemTask, _, _, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "task lifecycle", Kind: "system", TaskID: assigned.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if systemTask.TaskID != assigned.ID || systemTask.GroupID != assigned.ID ||
		systemTask.BigTaskID != assigned.BigTaskID || systemTask.BigTaskGoalSnapshot != assigned.BigTaskGoal ||
		BoardPostGroupKey(systemTask) != assigned.ID || BoardPostBigTaskKey(systemTask) != assigned.BigTaskID {
		t.Fatalf("task-linked system post = %+v, want task %s big task %s", systemTask, assigned.ID, assigned.BigTaskID)
	}

	raw, err := json.Marshal(BoardWorkerRequest{
		TaskID: assigned.ID, Attempt: assigned.Attempt,
		WorkerInstance: worker.WorkerInstance, Text: "worker note",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.HandleWorkerEvent(ctx, worker.ID, "worker.board", raw); err != nil {
		t.Fatal(err)
	}
	workerPost := boardPostByText(t, m.BoardTail(100), "worker note")
	if workerPost.TaskID != assigned.ID || workerPost.GroupID != assigned.ID ||
		workerPost.BigTaskID != assigned.BigTaskID || workerPost.BigTaskGoalSnapshot != assigned.BigTaskGoal ||
		workerPost.TaskGoalSnapshot != assigned.Goal || workerPost.Attempt != assigned.Attempt {
		t.Fatalf("worker board post = %+v", workerPost)
	}

	if _, _, _, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "bad task", Kind: "post", TaskID: "missing-task",
	}); err == nil {
		t.Fatal("unknown taskId was accepted")
	}
}

func TestBoardScheduledTaskChainGroupsUnderOrigin(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	root, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "Verify parser rename", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	follow, err := m.CreateTask(ctx, CreateTaskRequest{
		Goal: fmt.Sprintf("[Swarm scheduled task s1; originating task %s]\nOriginal task: Verify parser rename\nFollow-up: check again", root.ID),
		Mode: "read",
	})
	if err != nil {
		t.Fatal(err)
	}
	rootPost, _, _, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "root note", Kind: "post", TaskID: root.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	followPost, _, _, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "follow note", Kind: "post", TaskID: follow.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, post := range []BoardPost{rootPost, followPost} {
		if post.GroupID != root.ID || post.BigTaskID != root.BigTaskID ||
			post.BigTaskGoalSnapshot != root.BigTaskGoal || BoardPostGroupKey(post) != root.ID {
			t.Fatalf("scheduled chain post group = %+v, want task-chain root %s big task %s", post, root.ID, root.BigTaskID)
		}
	}
	if rootPost.TaskID != root.ID || followPost.TaskID != follow.ID {
		t.Fatalf("scheduled chain task IDs = %q, %q", rootPost.TaskID, followPost.TaskID)
	}

	posts, _, _, _, err := m.BoardReadFiltered("reader", 0, false, false, BoardReadFilter{Group: root.ID}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]bool{}
	for _, post := range posts {
		texts[post.Text] = true
		if post.GroupID != root.ID || post.BigTaskID != root.BigTaskID || post.BigTaskGoalSnapshot != root.BigTaskGoal {
			t.Fatalf("filtered group post lost context: %+v", post)
		}
	}
	if !texts["root note"] || !texts["follow note"] {
		t.Fatalf("group filter returned %+v", posts)
	}
}

func TestBoardLegacyPostsMigrateAndFilteredPaginationKeepsContext(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	root, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "Root task title", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	follow, err := m.CreateTask(ctx, CreateTaskRequest{
		Goal: fmt.Sprintf("[Swarm scheduled task s1; originating task %s]\nFollow-up: more", root.ID),
		Mode: "read",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []BoardRequest{
		{Author: "api", Text: "legacy general", Kind: "post"},
		{Author: "api", Text: "legacy root", Kind: "post", TaskID: root.ID},
		{Author: "api", Text: "legacy follow", Kind: "post", TaskID: follow.ID},
		{Author: "monitor", Text: "legacy watchdog", Kind: "watchdog"},
	} {
		if _, err := m.board.append(req); err != nil {
			t.Fatal(err)
		}
	}
	tail := m.BoardTail(50)
	if post := boardPostByText(t, tail, "legacy general"); post.GroupID != "" || post.BigTaskID != "" ||
		BoardPostGroupKey(post) != "" || BoardPostBigTaskKey(post) != "" {
		t.Fatalf("legacy general post = %+v", post)
	}
	for _, text := range []string{"legacy root", "legacy follow"} {
		post := boardPostByText(t, tail, text)
		if post.GroupID != root.ID || post.BigTaskID != root.BigTaskID ||
			post.BigTaskGoalSnapshot != root.BigTaskGoal || BoardPostBigTaskKey(post) != root.BigTaskID {
			t.Fatalf("%s did not migrate to root group: %+v", text, post)
		}
	}
	if post := boardPostByText(t, tail, "legacy watchdog"); BoardPostGroupKey(post) != "" || BoardPostBigTaskKey(post) != "" {
		t.Fatalf("legacy watchdog post = %+v", post)
	}

	byTask, _, _, _, err := m.BoardReadFiltered("task-reader", 0, false, false, BoardReadFilter{TaskID: root.ID}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundLegacyRoot := false
	for _, post := range byTask {
		if post.TaskID != root.ID {
			t.Fatalf("taskId filter returned foreign task post: %+v", post)
		}
		if post.Text == "legacy root" {
			foundLegacyRoot = true
		}
	}
	if !foundLegacyRoot {
		t.Fatalf("taskId filter = %+v", byTask)
	}
	byGeneral, _, _, _, err := m.BoardReadFiltered("general-reader", 0, false, false, BoardReadFilter{TaskID: "general"}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundLegacyGeneral := false
	for _, post := range byGeneral {
		if BoardPostBigTaskKey(post) != "" {
			t.Fatalf("taskId=general filter returned big-task post: %+v", post)
		}
		if post.Text == "legacy general" {
			foundLegacyGeneral = true
		}
	}
	if !foundLegacyGeneral {
		t.Fatalf("taskId=general filter = %+v", byGeneral)
	}
	byGroup, _, _, _, err := m.BoardReadFiltered("group-reader", 0, false, false, BoardReadFilter{Group: root.ID}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundLegacyRoot, foundLegacyFollow := false, false
	for _, post := range byGroup {
		if post.GroupID != root.ID || post.BigTaskID != root.BigTaskID {
			t.Fatalf("group filter returned foreign post: %+v", post)
		}
		switch post.Text {
		case "legacy root":
			foundLegacyRoot = true
		case "legacy follow":
			foundLegacyFollow = true
		}
	}
	if !foundLegacyRoot || !foundLegacyFollow {
		t.Fatalf("group filter = %+v", byGroup)
	}

	page1, next1, more1, _, err := m.BoardReadFiltered("page-reader", 0, false, false, BoardReadFilter{Group: root.ID}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 1 || !more1 {
		t.Fatalf("page1 = %+v more=%v", page1, more1)
	}
	page2, _, more2, _, err := m.BoardReadFiltered("page-reader", next1, true, false, BoardReadFilter{Group: root.ID}, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) == 0 || more2 {
		t.Fatalf("page2 = %+v more=%v", page2, more2)
	}
	foundRoot, foundFollow := false, false
	for _, post := range append(page1, page2...) {
		if post.Text == "legacy root" {
			foundRoot = true
		}
		if post.Text == "legacy follow" {
			foundFollow = true
		}
		line := BoardPostReadLine(post, 0)
		if !strings.Contains(line, "bigTask "+root.BigTaskID) ||
			!strings.Contains(line, "group "+root.ID) || !strings.Contains(line, "goal "+root.BigTaskGoal) {
			t.Fatalf("paged read line lost group context: %q", line)
		}
	}
	if !foundRoot || !foundFollow {
		t.Fatalf("paged read lost legacy posts: root=%v follow=%v", foundRoot, foundFollow)
	}

	// Filtered reads are scoped queries; they must not consume the normal cursor.
	normal, _ := m.BoardRead("page-reader", 0, false, false)
	if len(normal) < 4 {
		t.Fatalf("filtered reads consumed normal cursor: %+v", normal)
	}
}
