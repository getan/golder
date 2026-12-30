package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoardPostDeliversMentionsAndKeepsIdleUnread(t *testing.T) {
	ctx := context.Background()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	running, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "review the API", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, running.ID)
	if err != nil {
		t.Fatal(err)
	}
	if assigned.Status != TaskRunning {
		t.Fatalf("assigned status = %s, want running", assigned.Status)
	}
	if tail := m.BoardTail(20); len(tail) == 0 || !containsBoardText(tail, "Created task") {
		t.Fatalf("task lifecycle was not mirrored to the board: %+v", tail)
	}

	post, notified, warnings, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "@api please check #1", Kind: "post",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(post.Mentions) != 1 || post.Mentions[0] != "api" {
		t.Fatalf("mentions = %v", post.Mentions)
	}
	if len(notified) != 1 || notified[0] != "api" || len(warnings) != 0 {
		t.Fatalf("notified=%v warnings=%v", notified, warnings)
	}
	if unread := m.BoardUnread("api"); len(unread) != 0 {
		t.Fatalf("delivered mention remained unread: %+v", unread)
	}
	backend.mu.Lock()
	var sent *sendRecord
	for i := range backend.sends {
		if backend.sends[i].WorkerID == running.ID && backend.sends[i].Method == "board.notify" {
			item := backend.sends[i]
			sent = &item
		}
	}
	backend.mu.Unlock()
	if sent == nil {
		t.Fatal("running worker never received board.notify")
	}
	var message TaskMessage
	if err := json.Unmarshal(sent.Params, &message); err != nil {
		t.Fatal(err)
	}
	if message.TaskID != task.ID || !strings.Contains(message.Body, fmt.Sprintf("#%d coordinator", post.Seq)) ||
		!strings.Contains(message.Body, "@api please check #1") {
		t.Fatalf("board notification = %+v", message)
	}

	idle, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "idle", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	idlePost, notified, _, err := m.BoardPost(ctx, BoardRequest{
		Author: "coordinator", Text: "@idle read the notes when you start", Kind: "post",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(notified) != 0 {
		t.Fatalf("idle worker was woken by a board mention: %v", notified)
	}
	unread := m.BoardUnread(idle.Name)
	if len(unread) != 1 || unread[0].Seq != idlePost.Seq {
		t.Fatalf("idle unread = %+v", unread)
	}
	if taken := m.TakeBoardUnread(idle.Name, idlePost.Seq); len(taken) != 1 {
		t.Fatalf("taken unread = %+v", taken)
	}
	if again := m.BoardUnread(idle.Name); len(again) != 0 {
		t.Fatalf("unread survived cursor advance: %+v", again)
	}

	posts, last := m.BoardRead("coordinator", 0, false, false)
	if len(posts) == 0 || last < idlePost.Seq {
		t.Fatalf("coordinator read = %d posts, cursor %d", len(posts), last)
	}
	if next, _ := m.BoardRead("coordinator", 0, false, false); len(next) != 0 {
		t.Fatalf("coordinator cursor did not advance: %+v", next)
	}
	if _, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "api", Text: "@you choose a lane", Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	if unreadYou := m.BoardUnread("you"); len(unreadYou) != 1 {
		t.Fatalf("@you unread = %+v", unreadYou)
	}
}

func containsBoardText(posts []BoardPost, want string) bool {
	for _, post := range posts {
		if strings.Contains(post.Text, want) {
			return true
		}
	}
	return false
}

func TestPlanStoreSetGetAndValidation(t *testing.T) {
	m := newTestManager(t)
	plan := SwarmPlan{
		Goal:  SwarmPlanGoal{Title: "Ship swarm board", Line: "coordinate independently"},
		Tasks: map[string]string{"task-1": "wire board", "writer": "review UI"},
		Threads: []SwarmPlanThread{{
			ID: "ui", Title: "Board UI", Goal: "overview and posts", Tasks: []string{"task-1"},
		}},
	}
	if err := m.SetPlan(plan); err != nil {
		t.Fatal(err)
	}
	got := m.Plan()
	if got.Goal.Title != plan.Goal.Title || got.Tasks["task-1"] != "wire board" || len(got.Threads) != 1 {
		t.Fatalf("plan roundtrip = %+v", got)
	}
	tooMany := SwarmPlan{}
	for i := 0; i < 13; i++ {
		tooMany.Threads = append(tooMany.Threads, SwarmPlanThread{Title: "t"})
	}
	if err := m.SetPlan(tooMany); err == nil {
		t.Fatal("invalid plan was accepted")
	}
	if got := m.Plan(); got.Goal.Title != plan.Goal.Title {
		t.Fatalf("invalid plan changed stored plan: %+v", got)
	}
}

func TestEvaluateWatchdogWaitsAndRateLimits(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	view := WorkspaceView{Tasks: []Task{{
		ID: "t1", Attempt: 1, Status: TaskReview, Goal: "review me",
	}}}
	state, alert := EvaluateWatchdog(now, view, WatchdogState{})
	if alert != "" || state.Signature == "" || !state.Since.Equal(now) {
		t.Fatalf("first evaluation = %+v alert=%q", state, alert)
	}
	if _, alert := EvaluateWatchdog(now.Add(WatchdogQuiet-time.Second), view, state); alert != "" {
		t.Fatalf("watchdog alerted before quiet period: %q", alert)
	}
	state, alert = EvaluateWatchdog(now.Add(WatchdogQuiet), view, state)
	if alert == "" || !strings.Contains(alert, "awaits review verdict") || state.Alerts != 1 {
		t.Fatalf("quiet-period alert = %+v %q", state, alert)
	}
	alertAt := state.LastAlert
	for want := 2; want <= WatchdogMax; want++ {
		nextAt := alertAt.Add(WatchdogRepeat)
		state, alert = EvaluateWatchdog(nextAt, view, state)
		if alert == "" || state.Alerts != want {
			t.Fatalf("repeat alert %d = %+v %q", want, state, alert)
		}
		alertAt = state.LastAlert
	}
	state, alert = EvaluateWatchdog(alertAt.Add(WatchdogRepeat), view, state)
	if alert != "" || state.Alerts != WatchdogMax {
		t.Fatalf("watchdog exceeded bound: %+v %q", state, alert)
	}
	done := view
	done.Tasks = []Task{{ID: "t1", Attempt: 1, Status: TaskDone, Goal: "done"}}
	state, alert = EvaluateWatchdog(alertAt, done, state)
	if alert != "" || state.Signature != "" || state.Alerts != 0 {
		t.Fatalf("resolved issue did not reset watchdog: %+v %q", state, alert)
	}
}

func TestEvaluateWatchdogDetectsQuestionChangesAndMissingWorker(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		view  WorkspaceView
		after string
	}{
		{
			name:  "question",
			view:  WorkspaceView{Tasks: []Task{{ID: "q1", Attempt: 1, Status: TaskBlocked, BlockedReason: "question"}}},
			after: "coordinator's answer",
		},
		{
			name:  "changes",
			view:  WorkspaceView{Tasks: []Task{{ID: "c1", Attempt: 1, Status: TaskChangesRequested}}},
			after: "not reopened",
		},
		{
			name:  "missing worker",
			view:  WorkspaceView{Tasks: []Task{{ID: "r1", Attempt: 1, Status: TaskRunning, Assignee: "gone"}}},
			after: "missing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, _ := EvaluateWatchdog(now, tc.view, WatchdogState{})
			_, alert := EvaluateWatchdog(now.Add(WatchdogQuiet), tc.view, state)
			if !strings.Contains(alert, tc.after) {
				t.Fatalf("alert = %q, want containment of %q", alert, tc.after)
			}
		})
	}
}

func TestManagerWorktreeWorkerUsesSeparateCopy(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	ctx := context.Background()
	repo := t.TempDir()
	if _, err := runGit(ctx, repo, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("worktree test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base, err := runGit(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	session := "worktree-session"
	cleanupRoot := filepath.Join(filepath.Dir(repo), ".golder-worktrees", session)
	t.Cleanup(func() { _ = os.RemoveAll(cleanupRoot) })
	m, err := NewManager(filepath.Join(t.TempDir(), session), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "isolated", Project: repo, WorkspaceMode: WorkspaceModeWorktree})
	if err != nil {
		t.Fatal(err)
	}
	if worker.WorkspaceMode != WorkspaceModeWorktree || worker.Worktree == "" || worker.WorktreeBranch == "" {
		t.Fatalf("worktree metadata = %+v", worker)
	}
	if worker.WorktreeGitDir == "" || worker.WorktreeCommonDir == "" {
		t.Fatalf("worktree git metadata = %+v", worker)
	}
	if worker.Project != worker.Worktree {
		t.Fatalf("worker project = %q, want worktree %q", worker.Project, worker.Worktree)
	}
	info, err := os.Stat(worker.Project)
	if err != nil || !info.IsDir() {
		t.Fatalf("worktree checkout missing: %v", err)
	}
	if rel, err := filepath.Rel(repo, worker.Worktree); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("worktree %q is inside repo %q (rel=%q err=%v)", worker.Worktree, repo, rel, err)
	}
	branchBase, err := runGit(ctx, repo, "rev-parse", "refs/heads/"+worker.WorktreeBranch)
	if err != nil || branchBase != base {
		t.Fatalf("worktree branch base = %q, want %q (err=%v)", branchBase, base, err)
	}
	goal := WithWorkerWorkspace("fix the issue", worker)
	if len(goal) > 4096 || !strings.Contains(goal, worker.WorktreeBranch) || !strings.Contains(goal, worker.Worktree) {
		t.Fatalf("worktree context missing or too long: %q", goal)
	}

	shared, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "shared", Project: repo})
	if err != nil {
		t.Fatal(err)
	}
	if shared.WorkspaceMode != WorkspaceModeShared || shared.Project != repo || WithWorkerWorkspace("plain", shared) != "plain" {
		t.Fatalf("shared worker changed: %+v", shared)
	}
	for _, name := range []string{"all", "you", "coordinator", "monitor", "bad/name"} {
		if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: name, Project: repo}); err == nil {
			t.Fatalf("invalid or reserved worker name %q was accepted", name)
		}
	}
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "Shared", Project: repo}); err == nil {
		t.Fatal("case-insensitive duplicate worker name was accepted")
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "commit worktree", Mode: "write", Repo: worker.Project})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundGitDir := false
	for _, grant := range assigned.WorktreeGrants {
		if grant.Path == worker.WorktreeGitDir {
			foundGitDir = true
		}
	}
	if !foundGitDir || len(assigned.WorktreeGrants) < 3 {
		t.Fatalf("worktree task grants = %+v", assigned.WorktreeGrants)
	}
	for _, grant := range assigned.WorktreeGrants {
		if strings.Contains(grant.Allow, "w") || strings.Contains(grant.Allow, "e") {
			t.Fatalf("worktree worker received Git write grant: %+v", grant)
		}
	}
	if err := os.WriteFile(filepath.Join(worker.Project, "worktree-note.txt"), []byte("hello from worktree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewed, err := m.SubmitReview(ctx, assigned.ID, assigned.Attempt, assigned.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reviewed.WorktreeDiff, "worktree-note.txt") {
		t.Fatalf("review diff did not include worker change: %q", reviewed.WorktreeDiff)
	}
	if _, err := m.ReviewTask(ctx, assigned.ID, ReviewRequest{
		Verdict: "approve", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	committed, err := runGit(ctx, repo, "rev-parse", "refs/heads/"+worker.WorktreeBranch)
	if err != nil || committed == base {
		t.Fatalf("approved worktree task was not committed: head=%q base=%q err=%v", committed, base, err)
	}
}
