package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

func (m *Manager) boardRecipientLock(name string) *sync.Mutex {
	name = strings.ToLower(strings.TrimSpace(name))
	m.boardDeliverMu.Lock()
	defer m.boardDeliverMu.Unlock()
	if m.boardDeliverLocks == nil {
		m.boardDeliverLocks = make(map[string]*sync.Mutex)
	}
	lock := m.boardDeliverLocks[name]
	if lock == nil {
		lock = &sync.Mutex{}
		m.boardDeliverLocks[name] = lock
	}
	return lock
}

func (m *Manager) workerBoardName(worker Worker) string {
	if strings.TrimSpace(worker.Name) != "" {
		return strings.ToLower(worker.Name)
	}
	return strings.ToLower(worker.ID)
}

func (m *Manager) findBoardWorker(name string) (Worker, bool) {
	name = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "@")))
	if name == "" {
		return Worker{}, false
	}
	for _, worker := range m.registry.List() {
		if m.workerBoardName(worker) == name || strings.EqualFold(worker.ID, name) {
			return worker, true
		}
	}
	return Worker{}, false
}

type boardTaskContext struct {
	tasks   map[string]Task
	origins map[string]string
}

func newBoardTaskContext(tasks []Task) boardTaskContext {
	ctx := boardTaskContext{tasks: make(map[string]Task, len(tasks)), origins: make(map[string]string)}
	for _, task := range tasks {
		ctx.tasks[task.ID] = task
		if origin := scheduledOriginTaskID(task.Goal); origin != "" {
			ctx.origins[task.ID] = origin
		}
	}
	return ctx
}

func (c boardTaskContext) infoFor(taskID string) (task Task, root, taskGoal, bigID, bigGoal string, ok bool) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return Task{}, "", "", "", "", false
	}
	task, ok = c.tasks[taskID]
	if !ok {
		return Task{}, taskID, "", taskID, "", false
	}
	root = taskThreadRoot(taskID, c.origins)
	if root == "" {
		root = taskID
	}
	taskGoal = strings.TrimSpace(task.Goal)
	bigID = strings.TrimSpace(task.BigTaskID)
	rootTask, haveRoot := c.tasks[root]
	if bigID == "" {
		if haveRoot && strings.TrimSpace(rootTask.BigTaskID) != "" {
			bigID = strings.TrimSpace(rootTask.BigTaskID)
		} else {
			bigID = root
		}
	}
	bigGoal = strings.TrimSpace(task.BigTaskGoal)
	if bigGoal == "" && haveRoot {
		if g := strings.TrimSpace(rootTask.BigTaskGoal); g != "" {
			bigGoal = g
		} else if g := strings.TrimSpace(rootTask.Goal); g != "" {
			bigGoal = g
		}
	}
	if bigGoal == "" {
		bigGoal = taskGoal
	}
	return task, root, taskGoal, bigID, bigGoal, true
}

func (c boardTaskContext) enrich(post BoardPost) BoardPost {
	post = cloneBoardPost(post)
	kind := strings.ToLower(strings.TrimSpace(post.Kind))
	author := strings.ToLower(strings.TrimSpace(post.Author))
	if kind == "watchdog" || author == "monitor" {
		post.TaskID, post.Attempt = "", 0
		post.GroupID, post.BigTaskID = "", ""
		post.BigTaskGoalSnapshot, post.TaskGoalSnapshot = "", ""
		return post
	}
	taskID := strings.TrimSpace(post.TaskID)
	if taskID != "" {
		if task, root, taskGoal, bigID, bigGoal, ok := c.infoFor(taskID); ok {
			post.TaskID = task.ID
			if post.Attempt == 0 {
				post.Attempt = task.Attempt
			}
			if post.GroupID == "" {
				post.GroupID = root
			}
			if post.TaskGoalSnapshot == "" {
				post.TaskGoalSnapshot = Brief(taskGoal, 240)
			}
			if post.BigTaskID == "" {
				post.BigTaskID = Brief(bigID, 80)
			}
			if post.BigTaskGoalSnapshot == "" {
				post.BigTaskGoalSnapshot = Brief(bigGoal, BoardTextMax)
			}
		} else {
			if post.GroupID == "" {
				post.GroupID = taskID
			}
			if post.BigTaskID == "" {
				if post.GroupID != "" {
					post.BigTaskID = Brief(post.GroupID, 80)
				} else {
					post.BigTaskID = Brief(taskID, 80)
				}
			}
			if post.BigTaskGoalSnapshot == "" {
				post.BigTaskGoalSnapshot = post.TaskGoalSnapshot
			}
		}
		if post.BigTaskID == "" {
			post.BigTaskID = Brief(post.GroupID, 80)
		}
		return post
	}
	// Legacy task/system posts may have only a task-chain GroupID or a stored
	// BigTaskID. Recover their big task from the task records when possible.
	if groupID := strings.TrimSpace(post.GroupID); groupID != "" {
		if task, root, _, bigID, bigGoal, ok := c.infoFor(groupID); ok {
			post.GroupID = root
			if post.BigTaskID == "" {
				post.BigTaskID = Brief(bigID, 80)
			}
			if post.BigTaskGoalSnapshot == "" {
				post.BigTaskGoalSnapshot = Brief(bigGoal, BoardTextMax)
			}
			if post.TaskGoalSnapshot == "" {
				post.TaskGoalSnapshot = Brief(task.Goal, 240)
			}
		} else {
			if post.BigTaskID == "" {
				post.BigTaskID = Brief(groupID, 80)
			}
			if post.BigTaskGoalSnapshot == "" {
				post.BigTaskGoalSnapshot = post.TaskGoalSnapshot
			}
		}
		return post
	}
	if bigID := strings.TrimSpace(post.BigTaskID); bigID != "" {
		if post.BigTaskGoalSnapshot == "" {
			post.BigTaskGoalSnapshot = post.TaskGoalSnapshot
		}
		return post
	}
	post.GroupID, post.BigTaskID = "", ""
	post.BigTaskGoalSnapshot, post.TaskGoalSnapshot = "", ""
	return post
}

func (m *Manager) enrichBoardPosts(posts []BoardPost) []BoardPost {
	if len(posts) == 0 {
		return posts
	}
	ctx := newBoardTaskContext(m.tasks.List())
	out := make([]BoardPost, len(posts))
	for i, post := range posts {
		out[i] = ctx.enrich(post)
	}
	return out
}

// normalizeBoardRequest assigns every post to a real task group where one
// applies. Worker posts already carry validated task identity; coordinator and
// user posts default to the current task unless they explicitly request the
// Swarm / General group via taskId="general" (or "swarm").
func clearBoardAttribution(req *BoardRequest) {
	req.TaskID, req.Attempt = "", 0
	req.GroupID, req.BigTaskID = "", ""
	req.BigTaskGoalSnapshot, req.TaskGoalSnapshot = "", ""
}

func (m *Manager) normalizeBoardRequest(req BoardRequest) (BoardRequest, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = "post"
	}
	req.Kind = kind
	author := strings.ToLower(strings.TrimSpace(req.Author))
	taskID := strings.TrimSpace(req.TaskID)
	if kind == "watchdog" || author == "monitor" ||
		strings.EqualFold(taskID, "general") || strings.EqualFold(taskID, "swarm") {
		clearBoardAttribution(&req)
		return req, nil
	}
	if taskID == "" {
		if kind != "post" || (author != "you" && author != "coordinator") {
			clearBoardAttribution(&req)
			return req, nil
		}
		tasks := m.tasks.List()
		task, ok := currentPlanTask(tasks)
		if !ok {
			clearBoardAttribution(&req)
			return req, nil
		}
		taskID = task.ID
	}
	tasks := m.tasks.List()
	ctx := newBoardTaskContext(tasks)
	task, root, taskGoal, bigID, bigGoal, ok := ctx.infoFor(taskID)
	if !ok {
		return req, fmt.Errorf("manager: board post task %q not found", Brief(taskID, 80))
	}
	req.TaskID = task.ID
	if req.Attempt == 0 {
		req.Attempt = task.Attempt
	}
	req.GroupID = Brief(root, 80)
	req.BigTaskID = Brief(bigID, 80)
	req.BigTaskGoalSnapshot = Brief(bigGoal, BoardTextMax)
	req.TaskGoalSnapshot = Brief(taskGoal, 240)
	return req, nil
}

// BoardPost appends a coordination post and delivers named mentions to workers
// that are currently in a running or blocked attempt. Idle workers keep the
// post unread and receive it as context on their next assignment; a mention
// never silently starts a new task.
func (m *Manager) BoardPost(ctx context.Context, req BoardRequest) (BoardPost, []string, []string, error) {
	normalized, err := m.normalizeBoardRequest(req)
	if err != nil {
		return BoardPost{}, nil, nil, err
	}
	req = normalized
	// An unread post can also be delivered on a later assignment. Reject it
	// before persisting, but allow replay to advance past the denied event.
	if author, ok := m.findBoardWorker(strings.TrimSpace(req.Author)); ok &&
		strings.EqualFold(author.PermissionMode, "ask") && BoardMentionSteersWorker(req.Text) {
		return BoardPost{}, nil, []string{m.workerBoardName(author) + ": worker mention delivery requires operator confirmation"}, nil
	}
	post, created, err := m.board.appendEvent(req)
	if err != nil {
		return BoardPost{}, nil, nil, err
	}
	if !created {
		return post, nil, nil, nil
	}
	// Check activity only under the recipient lock, including the interval
	// between collecting assignment notes and publishing TaskDispatching.
	recipients := map[string]string{}
	for _, mention := range post.Mentions {
		switch strings.ToLower(mention) {
		case "you", "coordinator", "monitor":
			continue
		case "all":
			for _, worker := range m.registry.List() {
				if strings.EqualFold(m.workerBoardName(worker), strings.ToLower(post.Author)) {
					continue
				}
				recipients[worker.ID] = m.workerBoardName(worker)
			}
		default:
			if worker, ok := m.findBoardWorker(mention); ok && !strings.EqualFold(m.workerBoardName(worker), strings.ToLower(post.Author)) {
				recipients[worker.ID] = m.workerBoardName(worker)
			}
		}
	}
	notified := make([]string, 0, len(recipients))
	warnings := []string{}
	if len(recipients) == 0 {
		return post, notified, warnings, nil
	}
	// Sort recipients only for deterministic output; delivery itself is per worker.
	ids := make([]string, 0, len(recipients))
	for id := range recipients {
		ids = append(ids, id)
	}
	slicesSortStrings(ids)
	for _, id := range ids {
		name := recipients[id]
		delivered, warns := m.deliverBoardRecipient(ctx, id, name)
		warnings = append(warnings, warns...)
		if delivered {
			notified = append(notified, name)
		}
	}
	return post, notified, warnings, nil
}

func (m *Manager) deliverBoardRecipient(ctx context.Context, id, name string) (bool, []string) {
	lock := m.boardRecipientLock(name)
	lock.Lock()
	defer lock.Unlock()
	return m.deliverBoardRecipientLocked(ctx, id, name)
}

func (m *Manager) deliverBoardRecipientLocked(ctx context.Context, id, name string) (bool, []string) {
	worker, ok := m.registry.Get(id)
	if !ok {
		return false, nil
	}
	task, ok := m.activeBoardTask(worker.ID)
	if !ok {
		return false, nil
	}
	posts := m.board.unread(name)
	delivered := false
	var warnings []string
	for len(posts) > 0 {
		body, batchSeq, count := boardNotificationBatch(posts, name)
		if count == 0 || batchSeq == 0 {
			break
		}
		payload, _ := json.Marshal(TaskMessage{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, Body: body})
		if err := m.backend.Send(ctx, worker, "board.notify", payload); err != nil {
			warnings = append(warnings, name+": "+Brief(err.Error(), 120))
			break
		}
		if err := m.board.setMentionRead(name, batchSeq); err != nil {
			warnings = append(warnings, name+": "+Brief(err.Error(), 120))
			break
		}
		delivered = true
		posts = posts[count:]
	}
	return delivered, warnings
}

// boardNotificationBatch selects oldest-first bounded UTF-8 text for one
// steering notification. The returned sequence is the last post actually
// included, so a delivery failure or truncation never consumes unread work.
func boardNotificationBatch(posts []BoardPost, name string) (string, uint64, int) {
	if len(posts) == 0 {
		return "", 0, 0
	}
	const maxBody = 4096
	header := "[swarm board] New posts for @" + name + ":\n\n"
	footer := "\n\nReply with the board_post tool. Task work still uses the normal task/review tools."
	if len(header)+len(footer) >= maxBody {
		return "", 0, 0
	}
	budget := maxBody - len(header) - len(footer)
	lines := make([]string, 0, 8)
	used := 0
	lastSeq := uint64(0)
	for _, post := range posts {
		if len(lines) >= 8 {
			break
		}
		line := TruncateUTF8(BoardPostLine(post, 1200), budget)
		if line == "" {
			continue
		}
		add := len(line)
		if len(lines) > 0 {
			add += 2 // "\n\n"
		}
		if used+add > budget {
			if len(lines) == 0 {
				line = TruncateUTF8(line, budget)
				add = len(line)
			} else {
				break
			}
		}
		lines = append(lines, line)
		used += add
		lastSeq = post.Seq
	}
	if len(lines) == 0 {
		return "", 0, 0
	}
	body := header + strings.Join(lines, "\n\n") + footer
	body = TruncateUTF8(body, maxBody)
	return body, lastSeq, len(lines)
}

func slicesSortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func (m *Manager) activeBoardTask(workerID string) (Task, bool) {
	var best Task
	found := false
	for _, task := range m.tasks.List() {
		if task.Assignee != workerID {
			continue
		}
		if task.Status != TaskDispatching && task.Status != TaskRunning && task.Status != TaskBlocked {
			continue
		}
		if !found || task.UpdatedAt.After(best.UpdatedAt) {
			best, found = task, true
		}
	}
	return best, found
}

// BoardTail returns the newest bounded posts for the UI and snapshots.
func (m *Manager) BoardTail(limit int) []BoardPost {
	if limit <= 0 {
		limit = BoardSnapshotMax
	}
	return m.enrichBoardPosts(m.board.tail(limit))
}

// BoardUnread returns mention posts the named viewer has not consumed.
func (m *Manager) BoardUnread(name string) []BoardPost {
	return m.enrichBoardPosts(m.board.unread(strings.ToLower(name)))
}

// takeUnreadBoardNotes snapshots the oldest unread mentions for a worker
// within a bounded prompt budget. The returned sequence is the last post
// actually included; callers advance the mention cursor only after the task
// dispatch is accepted.
func (m *Manager) takeUnreadBoardNotes(worker Worker) ([]string, uint64) {
	posts := m.board.unread(m.workerBoardName(worker))
	if len(posts) == 0 {
		return nil, 0
	}
	const maxNotes = 8
	const maxBytes = 3600
	notes := make([]string, 0, min(maxNotes, len(posts)))
	used := 0
	lastSeq := uint64(0)
	for _, post := range posts {
		if len(notes) >= maxNotes {
			break
		}
		line := TruncateUTF8(BoardPostLine(post, 700), 900)
		if line == "" {
			continue
		}
		if len(notes) > 0 && used+len(line) > maxBytes {
			break
		}
		if len(notes) == 0 && len(line) > maxBytes {
			line = TruncateUTF8(line, maxBytes)
		}
		notes = append(notes, line)
		used += len(line)
		lastSeq = post.Seq
	}
	return notes, lastSeq
}

func (m *Manager) applyBoardNotesToTask(task *Task, worker Worker) uint64 {
	notes, seq := m.takeUnreadBoardNotes(worker)
	task.BoardNotes = notes
	return seq
}

func (m *Manager) markBoardNotesRead(worker Worker, seq uint64) {
	if seq > 0 {
		_ = m.board.setMentionRead(m.workerBoardName(worker), seq)
	}
}

// BoardRead returns posts after the viewer's cursor and advances normal reading
// only. Mention delivery uses a separate cursor.
func (m *Manager) BoardRead(viewer string, since uint64, hasSince, mentionsOnly bool) ([]BoardPost, uint64) {
	posts, next, _, _, _ := m.BoardReadPage(viewer, since, hasSince, mentionsOnly, 80)
	return posts, next
}

// BoardReadPage returns one bounded page and never advances past posts the
// caller has not received.
func (m *Manager) BoardReadPage(viewer string, since uint64, hasSince, mentionsOnly bool, limit int) ([]BoardPost, uint64, bool, uint64, error) {
	return m.readBoardPage(viewer, since, hasSince, mentionsOnly, BoardReadFilter{}, limit, 0)
}

// BoardReadBudget bounds a page by serialized post bytes as well as count.
// Cursor advancement happens only for the returned page.
func (m *Manager) BoardReadBudget(viewer string, since uint64, hasSince, mentionsOnly bool, limit, maxBytes int) ([]BoardPost, uint64, bool, uint64, error) {
	return m.readBoardPage(viewer, since, hasSince, mentionsOnly, BoardReadFilter{}, limit, maxBytes)
}

// BoardReadFilter scopes a board query by big task, task or task-chain group.
// Values "general" and "swarm" select the Swarm / General section.
type BoardReadFilter struct {
	BigTaskID string
	TaskID    string
	Group     string
}

// BoardReadFiltered bounds a page by bigTaskId/taskId/group attribution as well
// as count and bytes. Filtered reads are scoped queries and do not consume the
// normal reading cursor.
func (m *Manager) BoardReadFiltered(viewer string, since uint64, hasSince, mentionsOnly bool, filter BoardReadFilter, limit, maxBytes int) ([]BoardPost, uint64, bool, uint64, error) {
	return m.readBoardPage(viewer, since, hasSince, mentionsOnly, filter, limit, maxBytes)
}

func (m *Manager) readBoardPage(viewer string, since uint64, hasSince, mentionsOnly bool, filter BoardReadFilter, limit, maxBytes int) ([]BoardPost, uint64, bool, uint64, error) {
	if limit <= 0 {
		limit = 80
	}
	filter.BigTaskID = strings.TrimSpace(filter.BigTaskID)
	filter.TaskID = strings.TrimSpace(filter.TaskID)
	filter.Group = strings.TrimSpace(filter.Group)
	ctx := newBoardTaskContext(m.tasks.List())
	var predicate func(BoardPost) bool
	if filter.BigTaskID != "" || filter.TaskID != "" || filter.Group != "" {
		predicate = func(post BoardPost) bool {
			enriched := ctx.enrich(post)
			bigKey := BoardPostBigTaskKey(enriched)
			groupKey := BoardPostGroupKey(enriched)
			if filter.TaskID != "" {
				if strings.EqualFold(filter.TaskID, "general") || strings.EqualFold(filter.TaskID, "swarm") {
					if bigKey != "" {
						return false
					}
				} else if enriched.TaskID != filter.TaskID {
					return false
				}
			}
			if filter.BigTaskID != "" {
				if strings.EqualFold(filter.BigTaskID, "general") || strings.EqualFold(filter.BigTaskID, "swarm") {
					if bigKey != "" {
						return false
					}
				} else if bigKey != filter.BigTaskID {
					return false
				}
			}
			if filter.Group != "" {
				switch strings.ToLower(filter.Group) {
				case "general", "swarm":
					if bigKey != "" {
						return false
					}
				default:
					if groupKey != filter.Group {
						return false
					}
				}
			}
			return true
		}
	}
	posts, next, hasMore, last, err := m.board.readPageFiltered(strings.ToLower(viewer), since, hasSince, mentionsOnly, limit, maxBytes, predicate)
	if err != nil {
		return nil, 0, false, 0, err
	}
	for i := range posts {
		posts[i] = ctx.enrich(posts[i])
	}
	return posts, next, hasMore, last, nil
}

// TakeBoardUnread returns unread mentions and advances the cursor to upTo.
func (m *Manager) TakeBoardUnread(name string, upTo uint64) []BoardPost {
	posts := m.enrichBoardPosts(m.board.unread(strings.ToLower(name)))
	if upTo == 0 {
		if len(posts) > 0 {
			upTo = posts[len(posts)-1].Seq
		} else {
			upTo = m.board.lastSeq()
		}
	}
	_ = m.board.setMentionRead(strings.ToLower(name), upTo)
	return posts
}

// BoardLastSeq reports the newest post sequence.
func (m *Manager) BoardLastSeq() uint64 { return m.board.lastSeq() }

// BoardSetRead advances the viewer cursor without returning posts.
func (m *Manager) BoardSetRead(name string, seq uint64) error {
	return m.board.setRead(strings.ToLower(name), seq)
}

// BoardMarkMentionsRead advances only the mention-delivery cursor. Ordinary
// browsing and notification consumption stay independent.
func (m *Manager) BoardMarkMentionsRead(name string, seq uint64) error {
	return m.board.setMentionRead(strings.ToLower(name), seq)
}

// LivePlanOverview returns the current task focus and the live plan derived
// from authoritative task and worker state.
func (m *Manager) LivePlanOverview() (PlanStatus, SwarmPlan) {
	tasks := m.tasks.List()
	status := PlanStatusFor(tasks)
	return status, DeriveLivePlan(status, tasks, m.registry.List())
}

// BoardWorkerRequest is the bounded payload a worker posts to the board.
type BoardWorkerRequest struct {
	TaskID         string `json:"taskId"`
	Attempt        int    `json:"attempt"`
	WorkerInstance string `json:"workerInstance"`
	Text           string `json:"text"`
	Channel        string `json:"channel,omitempty"`
}

func (m *Manager) boardWorkerEvent(ctx context.Context, workerID string, raw json.RawMessage) error {
	var req BoardWorkerRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.TaskID) == "" || req.Attempt < 1 || req.WorkerInstance == "" {
		return fmt.Errorf("manager: worker board post requires task identity")
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return ErrWorkerNotFound
	}
	task, ok := m.tasks.Get(req.TaskID)
	if !ok || task.Assignee != workerID || task.Attempt != req.Attempt || task.WorkerInstance != req.WorkerInstance {
		return fmt.Errorf("manager: worker board post does not match an active task")
	}
	if task.Status != TaskRunning && task.Status != TaskBlocked && task.Status != TaskReview {
		return fmt.Errorf("manager: worker board post requires an active task")
	}
	cursor, replayed := ctx.Value(replayKey{}).(replayCursor)
	if replayed && task.WorkerCursors != nil && task.WorkerCursors[task.WorkerInstance] >= cursor.seq {
		return nil
	}
	eventID := ""
	if replayed {
		eventID = fmt.Sprintf("%s/%d/%s/%d", task.ID, task.Attempt, task.WorkerInstance, cursor.seq)
	}
	_, _, _, err := m.BoardPost(ctx, BoardRequest{
		Author: m.workerBoardName(worker), Text: req.Text, Channel: req.Channel,
		Kind: "post", TaskID: req.TaskID, Attempt: req.Attempt, EventID: eventID,
	})
	if err != nil {
		return err
	}
	if replayed {
		m.mu.Lock()
		current, ok := m.tasks.Get(req.TaskID)
		if ok && current.Attempt == req.Attempt && current.WorkerInstance == req.WorkerInstance {
			current = withReplayCursor(current, cursor)
			_, err = m.appendTaskLocked(EventTaskProgress, current)
		}
		m.mu.Unlock()
	}
	return err
}

// mirrorTaskEvent appends a human-readable timeline post for significant task
// transitions. It never includes @mentions, so mirrored events cannot trigger
// worker wakeups recursively.
func (m *Manager) mirrorTaskEvent(kind EventKind, task Task) {
	if m.board == nil {
		return
	}
	workerName := "worker"
	if worker, ok := m.registry.Get(task.Assignee); ok {
		workerName = m.workerBoardName(worker)
	}
	author, text := "coordinator", ""
	switch kind {
	case EventTaskCreated:
		text = fmt.Sprintf("Created task %s: %s", Brief(task.ID, 40), Brief(task.Goal, 240))
	case EventTaskAssigned:
		author = "coordinator"
		text = fmt.Sprintf("Assigned task %s to %s: %s", Brief(task.ID, 40), workerName, Brief(task.Goal, 240))
	case EventTaskReview:
		author = workerName
		summary := ""
		for i := len(task.Evidence) - 1; i >= 0; i-- {
			if task.Evidence[i].Redacted && task.Evidence[i].Summary != "" {
				summary = Brief(task.Evidence[i].Summary, 260)
				break
			}
		}
		if summary == "" {
			summary = "no redacted evidence supplied"
		}
		text = fmt.Sprintf("%s submitted task %s for review: %s", workerName, Brief(task.ID, 40), summary)
	case EventTaskDone:
		text = fmt.Sprintf("Coordinator approved task %s", Brief(task.ID, 40))
	case EventTaskChangesRequested:
		comments := ""
		if len(task.Review.Comments) > 0 {
			comments = ": " + Brief(strings.Join(task.Review.Comments, "; "), 260)
		}
		text = fmt.Sprintf("Coordinator requested changes on task %s%s", Brief(task.ID, 40), comments)
	case EventTaskBlocked:
		reason := task.BlockedReason
		text = fmt.Sprintf("Task %s blocked%s", Brief(task.ID, 40), ": "+Brief(reason, 240))
		if q := openBlockingQuestion(task); q.ID != "" && q.Body != "" {
			text += " — " + Brief(q.Body, 220)
		}
	case EventTaskFailed:
		reason := task.BlockedReason
		if task.Failure != nil && task.Failure.Message != "" {
			reason = task.Failure.Message
		}
		text = fmt.Sprintf("Task %s failed: %s", Brief(task.ID, 40), Brief(reason, 260))
	case EventTaskDismissed:
		text = fmt.Sprintf("Task %s dismissed", Brief(task.ID, 40))
	case EventWorkerQuestion:
		author = workerName
		q := openBlockingQuestion(task)
		if q.ID == "" && len(task.Questions) > 0 {
			q = task.Questions[len(task.Questions)-1]
		}
		text = fmt.Sprintf("%s asks: %s", workerName, Brief(q.Body, 260))
	case EventManagerAnswer:
		q := openBlockingQuestion(task)
		answer := ""
		for i := len(task.Questions) - 1; i >= 0; i-- {
			if task.Questions[i].Status == "answered" || task.Questions[i].Status == "rejected" {
				answer = task.Questions[i].Answer
				break
			}
		}
		if answer == "" {
			answer = Brief(task.Progress.Step, 200)
		}
		text = fmt.Sprintf("Coordinator answered task %s: %s", Brief(task.ID, 40), Brief(answer, 240))
		_ = q
	case EventWorkerAnswer:
		author = workerName
		text = fmt.Sprintf("%s answered a manager question on task %s", workerName, Brief(task.ID, 40))
	default:
		return
	}
	if text == "" {
		return
	}
	req := BoardRequest{
		Author: author, Text: text, Kind: "system", Channel: "main",
		TaskID: task.ID, Attempt: task.Attempt,
	}
	if normalized, err := m.normalizeBoardRequest(req); err == nil {
		req = normalized
	}
	_, _ = m.board.append(req)
}
