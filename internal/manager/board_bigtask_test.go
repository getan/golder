package manager

import (
	"fmt"
	"strings"
	"testing"
)

func TestCreateTaskBigTaskPerRunAndScheduledInheritance(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	run1 := WithCoordinatorRun(ctx, "run-1")
	first, err := m.CreateTask(run1, CreateTaskRequest{Goal: "Big task one", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.CreateTask(run1, CreateTaskRequest{Goal: "Second task", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if first.BigTaskID == "" || second.BigTaskID != first.BigTaskID ||
		first.BigTaskGoal != "Big task one" || second.BigTaskGoal != first.BigTaskGoal {
		t.Fatalf("same-run tasks = %+v / %+v", first, second)
	}
	run2 := WithCoordinatorRun(ctx, "run-2")
	third, err := m.CreateTask(run2, CreateTaskRequest{Goal: "Big task two", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if third.BigTaskID == first.BigTaskID || third.BigTaskGoal != "Big task two" {
		t.Fatalf("new run task = %+v, want new big task", third)
	}
	follow, err := m.CreateTask(run2, CreateTaskRequest{
		Goal: fmt.Sprintf("[Swarm scheduled task s1; originating task %s]\nFollow-up: recheck", first.ID),
		Mode: "read",
	})
	if err != nil {
		t.Fatal(err)
	}
	if follow.BigTaskID != first.BigTaskID || follow.BigTaskGoal != first.BigTaskGoal {
		t.Fatalf("scheduled follow-up big task = %+v, want %s/%q", follow, first.BigTaskID, first.BigTaskGoal)
	}
	legacy := first
	legacy.ID, legacy.BigTaskID, legacy.BigTaskGoal = "legacy-root", "", ""
	if got := BigTaskIDForTask("legacy-root", []Task{legacy}); got != "legacy-root" {
		t.Fatalf("legacy big task fallback = %q", got)
	}
}

func TestBoardReadBigTaskFilterIncludesSystemLifecycleAndExcludesGeneral(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	run1 := WithCoordinatorRun(ctx, "big-run-1")
	task1, err := m.CreateTask(run1, CreateTaskRequest{Goal: "Big goal alpha", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task2, err := m.CreateTask(run1, CreateTaskRequest{Goal: "Child task two", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	run2 := WithCoordinatorRun(ctx, "big-run-2")
	other, err := m.CreateTask(run2, CreateTaskRequest{Goal: "Big goal beta", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []BoardRequest{
		{Author: "coordinator", Text: "alpha note", Kind: "post", TaskID: task1.ID},
		{Author: "coordinator", Text: "child note", Kind: "post", TaskID: task2.ID},
		{Author: "coordinator", Text: "beta note", Kind: "post", TaskID: other.ID},
		{Author: "coordinator", Text: "general note", Kind: "post", TaskID: "general"},
		{Author: "monitor", Text: "watchdog note", Kind: "watchdog"},
	} {
		if _, _, _, err := m.BoardPost(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	posts, _, _, _, err := m.BoardReadFiltered("reader", 0, false, false, BoardReadFilter{BigTaskID: task1.BigTaskID}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]bool{}
	for _, post := range posts {
		texts[post.Text] = true
		if BoardPostBigTaskKey(post) != task1.BigTaskID {
			t.Fatalf("bigTaskId filter returned foreign post: %+v", post)
		}
	}
	for _, want := range []string{"Created task", "alpha note", "child note"} {
		if !strings.Contains(strings.Join(postsTexts(posts), "\n"), want) && !texts[want] {
			t.Fatalf("bigTaskId filter missing %q: %+v", want, posts)
		}
	}
	for _, blocked := range []string{"beta note", "general note", "watchdog note"} {
		if texts[blocked] {
			t.Fatalf("bigTaskId filter leaked %q: %+v", blocked, posts)
		}
	}
	line := BoardPostReadLine(posts[0], 0)
	for _, want := range []string{"bigTask " + task1.BigTaskID, "goal Big goal alpha"} {
		if !strings.Contains(line, want) {
			t.Fatalf("board_read label missing %q: %q", want, line)
		}
	}
	general, _, _, _, err := m.BoardReadFiltered("general-reader", 0, false, false, BoardReadFilter{Group: "general"}, 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	generalTexts := map[string]bool{}
	for _, post := range general {
		generalTexts[post.Text] = true
		if BoardPostBigTaskKey(post) != "" {
			t.Fatalf("group=general returned attributed post: %+v", post)
		}
	}
	if !generalTexts["general note"] || !generalTexts["watchdog note"] || len(general) != 2 {
		t.Fatalf("general filter = %+v", general)
	}
}

func postsTexts(posts []BoardPost) []string {
	out := make([]string, 0, len(posts))
	for _, post := range posts {
		out = append(out, post.Text)
	}
	return out
}
