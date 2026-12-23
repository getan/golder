package manager

import (
	"strings"
	"testing"
	"time"
)

func TestBriefMultilineKeepsLinesAndBounds(t *testing.T) {
	got := BriefMultiline("first line\r\n\r\n\r\nsecond\tline", 200)
	want := "first line\n\nsecond line"
	if got != want {
		t.Fatalf("BriefMultiline = %q, want %q", got, want)
	}
	long := BriefMultiline(strings.Repeat("x", 20), 10)
	if len([]rune(long)) != 11 || !strings.HasSuffix(long, "…") {
		t.Fatalf("bounded multiline = %q", long)
	}
}

func TestProjectViewKeepsMultilineOutputTail(t *testing.T) {
	output := "line one\nline two\n" + strings.Repeat("x", 400)
	task := Task{ID: "task", Assignee: "w", Status: TaskRunning, Goal: "inspect",
		Progress: TaskProgress{OutputTail: output}}
	view := ProjectView([]Worker{{ID: "w", Name: "worker"}}, []Task{task}, time.Now())
	if len(view.Workers) != 1 {
		t.Fatalf("workers = %+v", view.Workers)
	}
	got := view.Workers[0].OutputTail
	if !strings.Contains(got, "line one\nline two\n") {
		t.Fatalf("output lines were flattened: %q", got)
	}
	if len([]rune(got)) <= 300 {
		t.Fatalf("output was clipped at the old 300-rune limit: %d runes", len([]rune(got)))
	}
}
