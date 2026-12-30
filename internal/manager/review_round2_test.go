package manager

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/permissions"
)

type blockingAssignBackend struct {
	*fakeBackend
	started chan struct{}
	release chan struct{}
}

func (b *blockingAssignBackend) Send(ctx context.Context, worker Worker, method string, params json.RawMessage) error {
	if method == "task.assign" {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.fakeBackend.Send(ctx, worker, method, params)
}

func TestBoardMentionArrivingDuringDispatchIsDeliveredAfterRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	backend := &blockingAssignBackend{fakeBackend: newFakeBackend(), started: make(chan struct{}), release: make(chan struct{})}
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "work", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	assignErr := make(chan error, 1)
	go func() {
		_, err := m.AssignTask(ctx, task.ID, worker.ID)
		assignErr <- err
	}()
	select {
	case <-backend.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	type boardResult struct {
		notified []string
		err      error
	}
	boardDone := make(chan boardResult, 1)
	go func() {
		_, notified, _, err := m.BoardPost(ctx, BoardRequest{Author: "you", Text: "@api during dispatch", Kind: "post"})
		boardDone <- boardResult{notified: notified, err: err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for countBoardPostText(m, "@api during dispatch") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if countBoardPostText(m, "@api during dispatch") == 0 {
		t.Fatal("board post was not appended during dispatch")
	}
	close(backend.release)
	if err := <-assignErr; err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-boardDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if len(result.notified) == 0 {
			t.Fatal("mention arriving during dispatch was not delivered")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	current, ok := m.Task(task.ID)
	if !ok || current.Status != TaskRunning {
		t.Fatalf("task status = %v, want running", current.Status)
	}
	if unread := m.BoardUnread("api"); len(unread) != 0 {
		t.Fatalf("dispatch-window mention remained unread: %+v", unread)
	}
}

func TestBoardFutureSinceDoesNotAdvanceExistingCursor(t *testing.T) {
	m := newTestManager(t)
	if _, _, _, err := m.BoardPost(t.Context(), BoardRequest{Author: "api", Text: "existing", Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	posts, next, hasMore, last, err := m.BoardReadPage("viewer", 999, true, false, 80)
	if err != nil || len(posts) != 0 || hasMore || next != last {
		t.Fatalf("future since page posts=%d next=%d more=%v last=%d err=%v", len(posts), next, hasMore, last, err)
	}
	page, _, _, _, err := m.BoardReadPage("viewer", 0, false, false, 80)
	if err != nil || len(page) != 1 {
		t.Fatalf("existing post was skipped after future since: %+v err=%v", page, err)
	}
}

func setupWorktreeRepo(t *testing.T) (repo, frontend, base, session, cleanupRoot string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	repo = t.TempDir()
	frontend = filepath.Join(repo, "frontend")
	if err := os.MkdirAll(frontend, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "backend"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(frontend, "readme.txt"), []byte("frontend\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "backend", "readme.txt"), []byte("backend\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := runGit(ctx, repo, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base, err := runGit(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	session = "round2-session"
	cleanupRoot = filepath.Join(filepath.Dir(repo), ".golder-worktrees", session)
	t.Cleanup(func() { _ = os.RemoveAll(cleanupRoot) })
	return repo, frontend, base, session, cleanupRoot
}

func TestWorktreeReviewSnapshotIsImmutableAndRejectIsolation(t *testing.T) {
	repo, frontend, base, session, _ := setupWorktreeRepo(t)
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), session), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "snap", Project: frontend, WorkspaceMode: WorkspaceModeWorktree})
	if err != nil {
		t.Fatal(err)
	}
	if permissions.Canonical(worker.WorktreeSource) != permissions.Canonical(frontend) {
		t.Fatalf("worktree source project = %q, want %q", worker.WorktreeSource, frontend)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "change frontend", Mode: "write", Repo: worker.Project})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker.Project, "new.txt"), []byte("reviewed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewed, err := m.SubmitReview(ctx, assigned.ID, assigned.Attempt, assigned.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.WorktreeSnapshot.Commit == "" || !strings.Contains(reviewed.WorktreeDiff, "new.txt") {
		t.Fatalf("review snapshot/diff missing: snapshot=%+v diff=%q", reviewed.WorktreeSnapshot, reviewed.WorktreeDiff)
	}
	if err := os.WriteFile(filepath.Join(worker.Project, "new.txt"), []byte("changed after review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, assigned.ID, ReviewRequest{
		Verdict: "approve", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	}); err == nil || !strings.Contains(err.Error(), "changed since review") {
		t.Fatalf("post-review modification error = %v, want stale snapshot", err)
	}
	head, err := runGit(ctx, repo, "rev-parse", "refs/heads/"+worker.WorktreeBranch)
	if err != nil || head != base {
		t.Fatalf("head=%q base=%q err=%v", head, base, err)
	}
	if _, err := m.ReviewTask(ctx, assigned.ID, ReviewRequest{
		Verdict: "reject", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	next, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "next", Mode: "write", Repo: worker.Project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, next.ID, worker.ID); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("rejected worktree changes were reused: %v", err)
	}
}

func TestWorktreeSnapshotAndCommitStayInsideApprovedProject(t *testing.T) {
	repo, frontend, base, session, _ := setupWorktreeRepo(t)
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), session), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "scope", Project: frontend, WorkspaceMode: WorkspaceModeWorktree})
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "wrong repo", Mode: "write", Repo: worker.Worktree})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, wrong.ID, worker.ID); err == nil || !strings.Contains(err.Error(), "outside the worker checkout") {
		t.Fatalf("task outside approved project error = %v", err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "scoped change", Mode: "write", Repo: worker.Project})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker.Project, "inside.txt"), []byte("inside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker.Worktree, "backend", "outside.txt"), []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewed, err := m.SubmitReview(ctx, assigned.ID, assigned.Attempt, assigned.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.WorktreeSnapshot.Project != "frontend" {
		t.Fatalf("snapshot project = %q, want frontend", reviewed.WorktreeSnapshot.Project)
	}
	if strings.Contains(reviewed.WorktreeDiff, "backend/outside.txt") {
		t.Fatalf("snapshot diff escaped approved project: %q", reviewed.WorktreeDiff)
	}
	if _, err := runGit(ctx, worker.Worktree, "add", "backend/outside.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, worker.Worktree, "checkout", "-b", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, assigned.ID, ReviewRequest{Verdict: "approve"}); err == nil {
		t.Fatal("accepted another branch pointing at the same commit")
	}
	if _, err := runGit(ctx, worker.Worktree, "checkout", worker.WorktreeBranch); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReviewTask(ctx, assigned.ID, ReviewRequest{
		Verdict: "approve", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	head, err := runGit(ctx, repo, "rev-parse", "refs/heads/"+worker.WorktreeBranch)
	if err != nil || head == base {
		t.Fatalf("branch was not committed: head=%q base=%q err=%v", head, base, err)
	}
	files, err := runGit(ctx, repo, "ls-tree", "-r", "--name-only", worker.WorktreeBranch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(files, "frontend/inside.txt") || strings.Contains(files, "backend/outside.txt") {
		t.Fatalf("committed tree escaped approved project: %q", files)
	}
	if staged, err := runGit(ctx, worker.Worktree, "diff", "--cached", "--name-only"); err != nil || staged != "backend/outside.txt" {
		t.Fatalf("unexpected staged paths after approval: %q, %v", staged, err)
	}
}

func TestBoardDeniedMentionCannotReachLaterAssignment(t *testing.T) {
	m := newTestManager(t)
	w := Worker{ID: "writer", Name: "writer", PermissionMode: "ask"}
	if err := m.registry.Upsert(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	_, _, warnings, err := m.BoardPost(t.Context(), BoardRequest{Author: w.Name, Text: "@\x00api check"})
	if err != nil || len(warnings) == 0 || len(m.BoardUnread("api")) != 0 || m.BoardLastSeq() != 0 {
		t.Fatalf("denied mention persisted: warnings=%v err=%v seq=%d", warnings, err, m.BoardLastSeq())
	}
}
