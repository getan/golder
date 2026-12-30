package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
)

func countBoardPostText(m *Manager, text string) int {
	count := 0
	for _, post := range m.BoardTail(200) {
		if post.Text == text {
			count++
		}
	}
	return count
}

func TestWorkerBoardReplayIsIdempotentAcrossSyncAndRestart(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	backend := &replayBackend{fakeBackend: newFakeBackend()}
	var m *Manager
	t.Cleanup(func() {
		if m != nil {
			_ = m.Close()
		}
	})
	var err error
	m, err = NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "report", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	identity := Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}
	payload, err := json.Marshal(BoardWorkerRequest{
		TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Text: "replay board post",
	})
	if err != nil {
		t.Fatal(err)
	}
	backend.result = WorkerReplay{
		Subscription: identity, Running: true, LastSeq: 1,
		Events: []WorkerEvent{{Seq: 1, Method: "worker.board", Params: payload}},
	}
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got := countBoardPostText(m, "replay board post"); got != 1 {
		t.Fatalf("first sync posted %d copies, want 1", got)
	}
	current, _ := m.Task(task.ID)
	if got := current.WorkerCursors[task.WorkerInstance]; got != 1 {
		t.Fatalf("persisted replay cursor = %d, want 1", got)
	}
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got := countBoardPostText(m, "replay board post"); got != 1 {
		t.Fatalf("repeated sync posted %d copies, want 1", got)
	}
	if backend.last.FromSeq != 1 {
		t.Fatalf("repeated sync requested from %d, want 1", backend.last.FromSeq)
	}

	eventID := fmt.Sprintf("%s/%d/%s/%d", task.ID, task.Attempt, task.WorkerInstance, 1)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = nil
	m, err = NewManager(root, backend)
	if err != nil {
		t.Fatal(err)
	}
	if got := countBoardPostText(m, "replay board post"); got != 1 {
		t.Fatalf("restart loaded %d copies, want 1", got)
	}
	existing, created, err := m.board.appendEvent(BoardRequest{
		Author: "api", Text: "replay board post", Kind: "post", EventID: eventID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatalf("restart accepted duplicate event id %q as a new post", eventID)
	}
	if existing.Text != "replay board post" {
		t.Fatalf("duplicate event returned %+v", existing)
	}
	if err := m.SyncTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got := countBoardPostText(m, "replay board post"); got != 1 {
		t.Fatalf("post-restart sync posted %d copies, want 1", got)
	}
}

func TestBoardSystemTimelineNeverCreatesMentions(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	if _, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "document @all and @you behavior"}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, post := range m.BoardTail(20) {
		if post.Kind == "system" && strings.Contains(post.Text, "Created task") {
			found = true
			if len(post.Mentions) != 0 {
				t.Fatalf("system timeline mentions = %v", post.Mentions)
			}
		}
	}
	if !found {
		t.Fatal("created-task system timeline missing")
	}
	if unread := m.BoardUnread("you"); len(unread) != 0 {
		t.Fatalf("system timeline created @you unread: %+v", unread)
	}
	post, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "coordinator", Text: "maintenance @all", Kind: "system"})
	if err != nil {
		t.Fatal(err)
	}
	if len(post.Mentions) != 0 || len(m.BoardUnread("you")) != 0 {
		t.Fatalf("system BoardPost mentions=%v unread-you=%v", post.Mentions, m.BoardUnread("you"))
	}
}

func TestBoardReadPageDoesNotSwallowAndKeepsMentionCursorSeparate(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	seqs := make([]uint64, 0, 85)
	for i := 0; i < 85; i++ {
		post, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "coordinator", Text: fmt.Sprintf("note %d", i), Kind: "post"})
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, post.Seq)
	}
	page1, next1, more1, last, err := m.BoardReadPage("reader", 0, false, false, 80)
	if err != nil || len(page1) != 80 || !more1 || next1 != seqs[79] || last < seqs[84] {
		t.Fatalf("page1 len=%d next=%d more=%v last=%d err=%v", len(page1), next1, more1, last, err)
	}
	page2, next2, more2, _, err := m.BoardReadPage("reader", next1, true, false, 80)
	if err != nil || len(page2) != 5 || more2 || next2 != seqs[84] || page2[0].Seq != seqs[80] || page2[4].Seq != seqs[84] {
		t.Fatalf("page2 len=%d next=%d more=%v first=%d err=%v", len(page2), next2, more2, page2[0].Seq, err)
	}

	mention, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "api", Text: "@reader please check #1", Kind: "post"})
	if err != nil {
		t.Fatal(err)
	}
	if unread := m.BoardUnread("reader"); len(unread) != 1 || unread[0].Seq != mention.Seq {
		t.Fatalf("mention unread = %+v", unread)
	}
	normal, _, _, _, err := m.BoardReadPage("reader", 0, false, false, 80)
	if err != nil || len(normal) != 1 || normal[0].Seq != mention.Seq {
		t.Fatalf("normal read = %+v err=%v", normal, err)
	}
	if unread := m.BoardUnread("reader"); len(unread) != 1 {
		t.Fatalf("normal read consumed mention cursor: %+v", unread)
	}
	if err := m.BoardMarkMentionsRead("reader", mention.Seq); err != nil {
		t.Fatal(err)
	}
	if unread := m.BoardUnread("reader"); len(unread) != 0 {
		t.Fatalf("mention cursor did not advance: %+v", unread)
	}
	if again, _, _, _, err := m.BoardReadPage("reader", 0, false, false, 80); err != nil || len(again) != 0 {
		t.Fatalf("normal cursor replayed posts: %+v err=%v", again, err)
	}
}

func TestBoardNotificationUTF8AndBoardNotesAssignmentReopen(t *testing.T) {
	t.Run("utf8 notification is byte bounded", func(t *testing.T) {
		ctx := t.Context()
		backend := newFakeBackend()
		m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "review", Mode: "read"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
			t.Fatal(err)
		}
		post, notified, warnings, err := m.BoardPost(ctx, BoardRequest{
			Author: "coordinator", Text: "@api " + strings.Repeat("中", 1500), Kind: "post",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(notified) != 1 || notified[0] != "api" || len(warnings) != 0 {
			t.Fatalf("notified=%v warnings=%v", notified, warnings)
		}
		backend.mu.Lock()
		var sent *sendRecord
		for i := range backend.sends {
			if backend.sends[i].WorkerID == worker.ID && backend.sends[i].Method == "board.notify" {
				item := backend.sends[i]
				sent = &item
			}
		}
		backend.mu.Unlock()
		if sent == nil {
			t.Fatal("board notification was not sent")
		}
		var message TaskMessage
		if err := json.Unmarshal(sent.Params, &message); err != nil {
			t.Fatal(err)
		}
		if len(message.Body) > 4096 || !utf8.ValidString(message.Body) {
			t.Fatalf("notification bytes=%d validUTF8=%v", len(message.Body), utf8.ValidString(message.Body))
		}
		if !strings.Contains(message.Body, fmt.Sprintf("#%d coordinator", post.Seq)) {
			t.Fatalf("notification lost header: %q", message.Body)
		}
		if unread := m.BoardUnread("api"); len(unread) != 0 {
			t.Fatalf("delivered UTF-8 mention remained unread: %+v", unread)
		}
	})

	t.Run("assign batches oldest mentions without swallowing", func(t *testing.T) {
		ctx := t.Context()
		m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		idle, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "idle", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			if _, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "coordinator", Text: fmt.Sprintf("@idle note %d", i), Kind: "post"}); err != nil {
				t.Fatal(err)
			}
		}
		task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "start", Mode: "read"})
		if err != nil {
			t.Fatal(err)
		}
		assigned, err := m.AssignTask(ctx, task.ID, idle.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(assigned.BoardNotes) != 8 || !strings.Contains(assigned.BoardNotes[0], "note 0") || !strings.Contains(assigned.BoardNotes[7], "note 7") {
			t.Fatalf("assigned notes = %#v", assigned.BoardNotes)
		}
		remaining := m.BoardUnread(idle.Name)
		if len(remaining) != 2 || !strings.Contains(remaining[0].Text, "note 8") {
			t.Fatalf("remaining unread = %+v", remaining)
		}
	})

	t.Run("reopen injects fresh mentions", func(t *testing.T) {
		ctx := t.Context()
		m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "implement", Mode: "read"})
		if err != nil {
			t.Fatal(err)
		}
		task, err = m.AssignTask(ctx, task.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "needs_changes", Comments: []string{"revise"}}); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "coordinator", Text: "@api fresh requirement", Kind: "post"}); err != nil {
			t.Fatal(err)
		}
		if unread := m.BoardUnread("api"); len(unread) != 1 {
			t.Fatalf("pre-reopen unread = %+v", unread)
		}
		reopened, err := m.ReopenTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(reopened.BoardNotes) != 1 || !strings.Contains(reopened.BoardNotes[0], "fresh requirement") {
			t.Fatalf("reopened notes = %#v", reopened.BoardNotes)
		}
		if unread := m.BoardUnread("api"); len(unread) != 0 {
			t.Fatalf("reopen did not consume delivered mention: %+v", unread)
		}
	})
}

func TestEvaluateWatchdogTracksTasksIndependentlyAndSkipsManagerQuestion(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	viewA := WorkspaceView{Tasks: []Task{{ID: "A", Attempt: 1, Status: TaskReview}}}
	viewB := WorkspaceView{Tasks: []Task{{ID: "B", Attempt: 1, Status: TaskReview}}}
	state, alert := EvaluateWatchdog(now, viewA, WatchdogState{})
	if alert != "" {
		t.Fatalf("A alerted immediately: %q", alert)
	}
	state, alert = EvaluateWatchdog(now.Add(WatchdogQuiet), viewA, state)
	if !strings.Contains(alert, "task A") || state.Alerts != 1 {
		t.Fatalf("A alert = %+v %q", state, alert)
	}
	startB := now.Add(WatchdogQuiet)
	stateB, alert := EvaluateWatchdog(startB, viewB, state)
	if alert != "" {
		t.Fatalf("new task B inherited A's timer: %q", alert)
	}
	stateB, alert = EvaluateWatchdog(startB.Add(WatchdogQuiet-time.Second), viewB, stateB)
	if alert != "" {
		t.Fatalf("B alerted before its own quiet period: %q", alert)
	}
	stateB, alert = EvaluateWatchdog(startB.Add(WatchdogQuiet), viewB, stateB)
	if !strings.Contains(alert, "task B") || stateB.Alerts != 1 {
		t.Fatalf("B alert = %+v %q", stateB, alert)
	}

	managerQuestion := WorkspaceView{Tasks: []Task{{ID: "M", Attempt: 1, Status: TaskBlocked, BlockedReason: "manager_question"}}}
	state, alert = EvaluateWatchdog(now, managerQuestion, WatchdogState{})
	if alert != "" || len(state.Issues) != 0 || state.Signature != "" {
		t.Fatalf("manager_question should not alert the coordinator: %+v %q", state, alert)
	}
	for _, reason := range []string{"dispatch_unknown", "worker_unreachable"} {
		view := WorkspaceView{Tasks: []Task{{ID: reason, Attempt: 1, Status: TaskBlocked, BlockedReason: reason}}}
		quiet, _ := EvaluateWatchdog(now, view, WatchdogState{})
		_, alert := EvaluateWatchdog(now.Add(WatchdogQuiet), view, quiet)
		if !strings.Contains(alert, reason) {
			t.Fatalf("blocked reason %q alert = %q", reason, alert)
		}
	}
}

func TestPlanStoreCorruptFileAndThreadCopies(t *testing.T) {
	corrupt := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(corrupt, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPlanStore(corrupt); err == nil {
		t.Fatal("corrupt plan loaded without error")
	}
	m := newTestManager(t)
	plan := SwarmPlan{Tasks: map[string]string{"task-1": "description"}}
	for i := 0; i < 12; i++ {
		plan.Threads = append(plan.Threads, SwarmPlanThread{Title: fmt.Sprintf("thread %d", i), Tasks: []string{"task-1"}})
	}
	if err := m.SetPlan(plan); err != nil {
		t.Fatal(err)
	}
	got := m.Plan()
	if got.Threads[10].ID != "t11" || got.Threads[11].ID != "t12" {
		t.Fatalf("generated thread IDs = %q, %q", got.Threads[10].ID, got.Threads[11].ID)
	}
	got.Tasks["task-1"] = "changed"
	got.Threads[0].Tasks[0] = "changed"
	fresh := m.Plan()
	if fresh.Tasks["task-1"] != "description" || fresh.Threads[0].Tasks[0] != "task-1" {
		t.Fatalf("plan getter leaked internal slices: %+v", fresh)
	}
}

func TestProjectViewCompactsTaskHistory(t *testing.T) {
	task := Task{
		ID: "t", Goal: strings.Repeat("g", 1000), Status: TaskReview, Attempt: 1,
		Evidence:      []Evidence{{Summary: "evidence"}},
		ReviewHistory: []Review{{Verdict: "needs_changes"}},
		Advice:        []Advice{{Body: "advice"}},
		Questions: []Question{
			{ID: "q-open", Body: "question", Status: "open", Blocking: true},
			{ID: "q-done", Body: "old", Status: "answered"},
		},
		Review:         Review{Verdict: "needs_changes", Comments: []string{"comment"}, RequestedEvidence: []string{"evidence"}},
		WorktreeGrants: []PathGrant{{Path: "/git"}},
		UsageByWorker:  map[string]agentcore.TokenTotals{"w": {Responses: 1}},
		PathGrants:     []PathGrant{{Path: "/path"}},
		BoardNotes:     []string{"note"},
		WorkspaceNote:  "workspace",
		Progress:       TaskProgress{OutputTail: strings.Repeat("x", 500), FilesChanged: []FileChange{{Path: "a"}}},
	}
	view := ProjectView(nil, []Task{task}, time.Now())
	if len(view.Tasks) != 1 {
		t.Fatalf("tasks = %+v", view.Tasks)
	}
	got := view.Tasks[0]
	if len(got.Evidence) != 0 || len(got.ReviewHistory) != 0 || len(got.Advice) != 0 ||
		len(got.WorktreeGrants) != 0 || len(got.PathGrants) != 0 || got.UsageByWorker != nil ||
		len(got.BoardNotes) != 0 || len(got.Review.Comments) != 0 || len(got.Review.RequestedEvidence) != 0 ||
		len(got.Progress.FilesChanged) != 0 || len(got.Questions) != 1 || got.Questions[0].ID != "q-open" {
		t.Fatalf("view did not compact task history: %+v", got)
	}
	if len([]rune(got.Goal)) > 801 || len([]rune(got.Progress.OutputTail)) > 301 {
		t.Fatalf("view task strings were not bounded: goal=%d output=%d", len([]rune(got.Goal)), len([]rune(got.Progress.OutputTail)))
	}
}

type barrierBoardBackend struct {
	*fakeBackend
	notified chan string
	release  chan struct{}
}

func (b *barrierBoardBackend) Send(ctx context.Context, w Worker, method string, params json.RawMessage) error {
	if method != "board.notify" {
		return b.fakeBackend.Send(ctx, w, method, params)
	}
	var msg TaskMessage
	if err := json.Unmarshal(params, &msg); err != nil {
		return err
	}
	select {
	case b.notified <- msg.Body:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestBoardConcurrentMentionsDeliverOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	backend := &barrierBoardBackend{fakeBackend: newFakeBackend(), notified: make(chan string, 8), release: make(chan struct{})}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "review", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	go func() {
		_, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "you", Text: "@api first", Kind: "post"})
		errs <- err
	}()
	var bodies []string
	select {
	case body := <-backend.notified:
		bodies = append(bodies, body)
	case <-time.After(2 * time.Second):
		t.Fatal("first board notification did not start")
	}
	go func() {
		_, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "you", Text: "@api second", Kind: "post"})
		errs <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for countBoardPostText(m, "@api second") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if countBoardPostText(m, "@api second") == 0 {
		t.Fatal("second board post was not appended")
	}
	close(backend.release)
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("board post did not finish")
		}
	}
	for {
		select {
		case body := <-backend.notified:
			bodies = append(bodies, body)
		default:
			goto drained
		}
	}
drained:
	joined := strings.Join(bodies, "\n")
	if strings.Count(joined, "@api first") != 1 || strings.Count(joined, "@api second") != 1 {
		t.Fatalf("concurrent mentions were duplicated or lost: %q", joined)
	}
}

func TestBoardPersistenceRecoveryRollbackAndCompaction(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "board.jsonl")
	statePath := filepath.Join(dir, "board.state.json")
	b, err := openBoardStore(logPath, statePath, true)
	if err != nil {
		t.Fatal(err)
	}
	post, err := b.append(BoardRequest{Author: "api", Text: "@reader hi", Kind: "post"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := b.readPage("reader", 0, false, false, 10, 0); err != nil {
		t.Fatal(err)
	}
	if unread := b.unread("reader"); len(unread) != 1 {
		t.Fatalf("normal read consumed mention cursor before restart: %+v", unread)
	}
	reopened, err := OpenBoardStore(logPath, statePath)
	if err != nil {
		t.Fatal(err)
	}
	if unread := reopened.unread("reader"); len(unread) != 1 || unread[0].Seq != post.Seq {
		t.Fatalf("state version migration lost mention cursor: %+v", unread)
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"seq":99,"author":"api"`); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	repaired, err := openBoardStore(logPath, statePath, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repaired.append(BoardRequest{Author: "coordinator", Text: "after partial", Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	loaded, err := OpenBoardStore(logPath, statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !containsBoardText(loaded.tail(20), "after partial") {
		t.Fatalf("post after repaired partial tail was lost: %+v", loaded.tail(20))
	}

	blocked, err := openBoardStore(filepath.Join(t.TempDir(), "log"), filepath.Join(t.TempDir(), "state.json"), true)
	if err != nil {
		t.Fatal(err)
	}
	blockedState := filepath.Join(t.TempDir(), "state-is-dir")
	if err := os.MkdirAll(blockedState, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked.state = blockedState
	if err := blocked.setMentionRead("reader", 42); err == nil {
		t.Fatal("persistence into a directory unexpectedly succeeded")
	}
	if blocked.mentionReads["reader"] == 42 {
		t.Fatal("failed persistence mutated mention cursor in memory")
	}

	baseDir := t.TempDir()
	store, err := openBoardStore(filepath.Join(baseDir, "board.jsonl"), filepath.Join(baseDir, "state.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	store.posts = make([]BoardPost, 600)
	for i := range store.posts {
		store.posts[i] = BoardPost{Seq: uint64(i + 1), Author: "a", Text: strings.Repeat("x", 16000), Kind: "post"}
	}
	store.posts[0].Mentions = []string{"worker"}
	if err := store.compactLocked(); err != nil {
		t.Fatal(err)
	}
	if len(store.posts) >= 600 || len(store.posts) == 0 || store.posts[0].Seq != 1 {
		t.Fatalf("compaction kept=%d firstSeq=%d", len(store.posts), store.posts[0].Seq)
	}
}

func TestBoardReadBudgetAndMentionFilterDoNotPoisonCursor(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	for i := 0; i < 20; i++ {
		if _, _, _, err := m.BoardPost(ctx, BoardRequest{Author: "coordinator", Text: strings.Repeat("x", 300), Kind: "post"}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[uint64]bool{}
	for pages := 0; pages < 20; pages++ {
		posts, next, hasMore, _, err := m.BoardReadBudget("budget", 0, false, false, 80, 900)
		if err != nil {
			t.Fatal(err)
		}
		for _, post := range posts {
			if seen[post.Seq] {
				t.Fatalf("duplicate page seq %d", post.Seq)
			}
			seen[post.Seq] = true
		}
		if len(posts) > 0 && next != posts[len(posts)-1].Seq {
			t.Fatalf("next cursor %d does not match last returned %d", next, posts[len(posts)-1].Seq)
		}
		if !hasMore {
			break
		}
	}
	if len(seen) != 20 {
		t.Fatalf("byte-budget pagination returned %d unique posts, want 20", len(seen))
	}

	filterStore, err := openBoardStore(filepath.Join(t.TempDir(), "board.jsonl"), filepath.Join(t.TempDir(), "state.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filterStore.append(BoardRequest{Author: "api", Text: "plain", Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	if _, err := filterStore.append(BoardRequest{Author: "api", Text: "@viewer hi", Kind: "post"}); err != nil {
		t.Fatal(err)
	}
	mentions, _, _, _, err := filterStore.readPage("viewer", 0, false, true, 10, 0)
	if err != nil || len(mentions) != 1 {
		t.Fatalf("mentionsOnly page = %+v err=%v", mentions, err)
	}
	normal, _, _, _, err := filterStore.readPage("viewer", 0, false, false, 10, 0)
	if err != nil || len(normal) != 2 {
		t.Fatalf("mentionsOnly poisoned normal read: %+v err=%v", normal, err)
	}
}

func TestWatchdogObserveDueAcknowledgeKeepsDelayedIssues(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	taskA := Task{ID: "A", Attempt: 1, Status: TaskReview}
	taskB := Task{ID: "B", Attempt: 1, Status: TaskReview}
	viewA := WorkspaceView{Tasks: []Task{taskA}}
	observed := ObserveWatchdog(now, viewA, WatchdogState{})
	if due := WatchdogDue(now.Add(WatchdogQuiet), viewA, observed); due == "" {
		t.Fatal("A was not due after quiet period")
	}
	both := WorkspaceView{Tasks: []Task{taskA, taskB}}
	observed = ObserveWatchdog(now.Add(WatchdogQuiet), both, observed)
	foundB := false
	for key, item := range observed.Issues {
		if strings.Contains(key, ":B/") {
			foundB = true
			if !item.Since.Equal(now.Add(WatchdogQuiet)) {
				t.Fatalf("B Since = %s, want %s", item.Since, now.Add(WatchdogQuiet))
			}
		}
	}
	if !foundB || len(observed.Issues) != 2 {
		t.Fatalf("delayed observe lost B: %+v", observed.Issues)
	}
	next, alert := AcknowledgeWatchdog(now.Add(WatchdogQuiet), both, observed)
	if !strings.Contains(alert, "task A") || strings.Contains(alert, "task B") {
		t.Fatalf("first acknowledge alert = %q", alert)
	}
	_, alert = AcknowledgeWatchdog(now.Add(2*WatchdogQuiet), both, next)
	if !strings.Contains(alert, "task B") {
		t.Fatalf("B reminder after delay = %q", alert)
	}
}

type barrierCreateBackend struct {
	*fakeBackend
	entered chan string
	release chan struct{}
}

func (b *barrierCreateBackend) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	select {
	case b.entered <- req.Name:
	case <-ctx.Done():
		return Worker{}, ctx.Err()
	}
	select {
	case <-b.release:
		return b.fakeBackend.CreateWorker(ctx, req)
	case <-ctx.Done():
		return Worker{}, ctx.Err()
	}
}

func TestWorkerIdentityReservationIsGlobalAndMentionPreservesTrailingChars(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	backend := &barrierCreateBackend{fakeBackend: newFakeBackend(), entered: make(chan string, 1), release: make(chan struct{})}
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	firstErr := make(chan error, 1)
	go func() {
		_, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "api", Workspace: "one", Project: t.TempDir()})
		firstErr <- err
	}()
	select {
	case <-backend.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	secondErr := make(chan error, 1)
	go func() {
		_, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "API", Workspace: "two", Project: t.TempDir()})
		secondErr <- err
	}()
	select {
	case err := <-secondErr:
		if err == nil {
			t.Fatal("case-insensitive concurrent worker reservation succeeded")
		}
	case <-ctx.Done():
		t.Fatal("second concurrent creation did not reject")
	}
	close(backend.release)
	if err := <-firstErr; err != nil {
		t.Fatal(err)
	}
	if len(m.Workers()) != 1 {
		t.Fatalf("workers = %d, want 1", len(m.Workers()))
	}
	if got := parseBoardMentions("@api_ hello"); len(got) != 1 || got[0] != "api_" {
		t.Fatalf("trailing mention parsing = %v", got)
	}
	if !BoardMentionSteersWorker("@api_ hello") || BoardMentionSteersWorker("@you hello") {
		t.Fatal("mention steering classification is inconsistent")
	}
}
