package manager

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/getan/golder/internal/agentcore"
)

type WorkerView struct {
	ID, Name, Workspace, PaneID, SessionID, Project, Model string
	Provider                                               string
	Template                                               string
	WorkspaceMode                                          string
	Worktree                                               string
	WorktreeBranch                                         string
	Capabilities                                           []string
	Instance                                               string
	Status                                                 WorkerStatus
	// WorkerReason qualifies Status. It is deliberately not named Reason: that
	// field already carries the task's blocked reason below.
	WorkerReason                                                 string
	LastError                                                    string
	ProviderState                                                ProviderReadiness
	ProviderIssue                                                string
	ReadOnly                                                     bool
	Dispatchable                                                 bool
	LastSeenAt                                                   time.Time
	LastProgressAt                                               time.Time
	ActiveTool                                                   string
	ActiveToolID                                                 string
	ToolStartedAt                                                time.Time
	ToolElapsed                                                  time.Duration
	Stalled                                                      bool
	StallFor                                                     time.Duration
	StallReason                                                  string
	TaskID, Goal                                                 string
	TaskStatus                                                   TaskStatus
	Step, LastTool, OutputTail, Tests, Reason, Verdict, Question string
	QuestionID, Recommendation                                   string
	Attempt, Files, Tokens                                       int
	Usage                                                        agentcore.TokenTotals
	TotalUsage                                                   agentcore.TokenTotals
	Schedules                                                    []WorkerScheduleView `json:",omitempty"`
}

// WorkerScheduleView is an ephemeral, conversation-owned schedule projection.
type WorkerScheduleView struct {
	WorkerID, ID, Prompt, Mode, State, OriginTask, LastTaskID, Error string
	NextFire                                                         time.Time
}

type WorkspaceView struct {
	Workers       []WorkerView
	Attention     []string
	Tasks         []Task
	Board         []BoardPost
	PlanStatus    PlanStatus
	LivePlan      SwarmPlan
	BoardLastSeq  uint64
	BoardNeedsYou int
	TotalUsage    agentcore.TokenTotals
}

type ApprovalView struct {
	TaskID, WorkerID, Tool, Status string
}

// Approvals is a read-only projection. Managed headless workers fail closed
// when they need an operator, so there is no pending permission to grant here.
func (m *Manager) Approvals() []ApprovalView {
	out := []ApprovalView{}
	for _, task := range m.Tasks() {
		if task.Status == TaskBlocked && task.BlockedReason == "operator_required" {
			out = append(out, ApprovalView{task.ID, task.Assignee, Brief(task.Progress.LastTool, 48), "operator_required"})
		}
	}
	return out
}

func (m *Manager) View(now time.Time) WorkspaceView {
	return ProjectView(m.Workers(), m.Tasks(), now)
}

func ProjectView(workers []Worker, tasks []Task, now time.Time) WorkspaceView {
	view := WorkspaceView{Workers: make([]WorkerView, 0, len(workers)), Attention: []string{}, Tasks: make([]Task, 0, len(tasks))}
	byWorker := make(map[string]Task)
	usageByWorker := make(map[string]agentcore.TokenTotals)
	for _, task := range tasks {
		view.Tasks = append(view.Tasks, compactTaskForView(task))
		for workerID, usage := range task.UsageByWorker {
			total := usageByWorker[workerID]
			total.AddSnapshotDelta(agentcore.TokenTotals{}, usage)
			usageByWorker[workerID] = total
			view.TotalUsage.AddSnapshotDelta(agentcore.TokenTotals{}, usage)
		}
		old, ok := byWorker[task.Assignee]
		if !ok || workerTaskPriority(task.Status) < workerTaskPriority(old.Status) || workerTaskPriority(task.Status) == workerTaskPriority(old.Status) && (task.UpdatedAt.After(old.UpdatedAt) || task.UpdatedAt.Equal(old.UpdatedAt) && task.ID < old.ID) {
			byWorker[task.Assignee] = task
		}
	}
	attention := slices.Clone(tasks)
	slices.SortFunc(attention, func(a, b Task) int {
		return cmp.Or(cmp.Compare(taskPriority(a.Status), taskPriority(b.Status)), cmp.Compare(a.ID, b.ID))
	})
	for _, task := range attention {
		if taskPriority(task.Status) <= taskPriority(TaskReview) {
			view.Attention = append(view.Attention, task.ID)
		}
	}
	for _, worker := range workers {
		row := WorkerView{ID: worker.ID, Name: worker.Name, Workspace: worker.Workspace, PaneID: worker.PaneID, SessionID: worker.SessionID, Instance: worker.WorkerInstance,
			Project: worker.Project, Provider: worker.Provider, Model: worker.Model, Template: worker.Template, Capabilities: slices.Clone(worker.Capabilities),
			WorkspaceMode: worker.WorkspaceMode, Worktree: worker.Worktree, WorktreeBranch: worker.WorktreeBranch,
			Status: worker.Status, LastSeenAt: worker.LastSeenAt, ReadOnly: worker.GWPSocket == ""}
		row.WorkerReason, row.LastError = worker.Reason, Brief(worker.LastError, 160)
		row.TotalUsage = usageByWorker[worker.ID]
		row.ProviderState, row.ProviderIssue = worker.ProviderState, Brief(worker.ProviderIssue, 160)
		if !row.LastSeenAt.IsZero() && now.Sub(row.LastSeenAt) >= WorkerHeartbeatStaleAfter {
			switch row.Status {
			case WorkerStopped, WorkerFailed, WorkerDestroyed:
				// Terminal status is authoritative; stale heartbeat must not rewrite it.
			case WorkerIdle, WorkerReady:
				// Idle/reusable workers can outlive a heartbeat update without being
				// lost. Keep their status and expose the stale heartbeat as a reason.
				if row.WorkerReason == "" {
					row.WorkerReason = WorkerReasonStaleHeartbeat
				}
			default:
				row.Status = WorkerUnknown
				if row.WorkerReason == "" {
					row.WorkerReason = WorkerReasonStaleHeartbeat
				}
			}
		}
		worker.Status = row.Status
		row.Dispatchable = worker.DispatchableAt(now)
		if task, ok := byWorker[row.ID]; ok {
			row.TaskID, row.Goal, row.TaskStatus = task.ID, Brief(task.Goal, 4096), task.Status
			row.Attempt = task.Attempt
			row.LastTool, row.Tests = Brief(task.Progress.LastTool, 48), Brief(task.Progress.Tests, 80)
			row.OutputTail = BriefMultiline(task.Progress.OutputTail, 2000)
			row.Files, row.Tokens = len(task.Progress.FilesChanged), task.Progress.Tokens
			row.Usage = task.Progress.Usage
			row.LastProgressAt = task.Progress.LastProgressAt
			if task.Status == TaskDispatching || task.Status == TaskRunning {
				row.Step = Brief(task.Progress.Step, 80)
				row.ActiveTool = Brief(firstNonEmpty(task.Progress.ActiveTool, primaryActiveToolName(task.Progress)), 48)
				row.ActiveToolID = Brief(task.Progress.ActiveToolID, 48)
				row.ToolStartedAt = task.Progress.ToolStartedAt
				if name, elapsed := TaskActiveToolElapsed(task, now); name != "" {
					if row.ActiveTool == "" {
						row.ActiveTool = Brief(name, 48)
					}
					row.ToolElapsed = elapsed
				}
			}
			if stalled, elapsed, reason := TaskStallInfo(task, now); stalled {
				row.Stalled, row.StallFor, row.StallReason = true, elapsed, Brief(reason, 200)
			}
			row.Reason, row.Verdict = Brief(task.BlockedReason, 80), task.Review.Verdict
			if task.RecommendedAttempt != 0 && task.RecommendedAttempt == task.Attempt && task.RecommendedState == TaskStateKey(task) {
				row.Recommendation = Brief(task.Recommendation, 240)
			}
			for _, q := range task.Questions {
				if q.Status == "open" && q.Blocking {
					row.QuestionID, row.Question = q.ID, Brief(q.Body, 120)
					break
				}
			}
		}
		view.Workers = append(view.Workers, row)
	}
	slices.SortFunc(view.Workers, func(a, b WorkerView) int {
		return cmp.Or(
			cmp.Compare(workerViewRank(a.Status), workerViewRank(b.Status)),
			cmp.Compare(taskPriority(a.TaskStatus), taskPriority(b.TaskStatus)),
			cmp.Compare(a.Workspace, b.Workspace),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return view
}

// Terminal workers cannot be reused, so keep them out of the way at the end
// of the worker list. Their tasks still participate in attention separately.
func workerViewRank(status WorkerStatus) int {
	switch status {
	case WorkerStopped, WorkerUnknown, WorkerFailed, WorkerDestroyed:
		return 1
	default:
		return 0
	}
}

func compactTaskForView(task Task) Task {
	task = cloneTask(task)
	task.Goal = Brief(task.Goal, 800)
	task.WorkerName = Brief(task.WorkerName, 48)
	task.BlockedReason = Brief(task.BlockedReason, 160)
	task.PathGrants = nil
	task.WorktreeGrants = nil
	task.UsageByWorker = nil
	task.WorkerCursors = nil
	task.Evidence = nil
	task.ReviewHistory = nil
	task.Advice = nil
	task.Explanations = nil
	task.BoardNotes = nil
	task.WorkspaceNote = Brief(task.WorkspaceNote, 600)
	// The reviewer UI fetches the full task before confirming approval; snapshots
	// stay on the authoritative task record instead of every status projection.
	task.WorktreeDiff = ""
	task.WorktreeSnapshot = WorktreeSnapshot{}
	task.Recommendation = Brief(task.Recommendation, 240)
	task.Progress.Step = Brief(task.Progress.Step, 120)
	task.Progress.LastTool = Brief(task.Progress.LastTool, 80)
	task.Progress.ActiveTool = Brief(task.Progress.ActiveTool, 80)
	task.Progress.ActiveToolID = Brief(task.Progress.ActiveToolID, 80)
	if len(task.Progress.ActiveTools) > 16 {
		trimmed := make(map[string]ToolExecutionProgress, 16)
		for key, active := range task.Progress.ActiveTools {
			if len(trimmed) >= 16 {
				break
			}
			active.CallID, active.Name = Brief(active.CallID, 80), Brief(active.Name, 80)
			trimmed[Brief(key, 160)] = active
		}
		task.Progress.ActiveTools = trimmed
	} else if task.Progress.ActiveTools != nil {
		trimmed := make(map[string]ToolExecutionProgress, len(task.Progress.ActiveTools))
		for key, active := range task.Progress.ActiveTools {
			active.CallID, active.Name = Brief(active.CallID, 80), Brief(active.Name, 80)
			trimmed[Brief(key, 160)] = active
		}
		task.Progress.ActiveTools = trimmed
	}
	task.Progress.OutputTail = BriefMultiline(task.Progress.OutputTail, 300)
	task.Progress.FilesChanged = nil
	task.Progress.Tests = Brief(task.Progress.Tests, 160)
	task.Review.Comments = nil
	task.Review.RequestedEvidence = nil
	if task.Failure != nil {
		failure := *task.Failure
		failure.Message = Brief(failure.Message, 200)
		failure.Source = Brief(failure.Source, 80)
		task.Failure = &failure
	}
	questions := make([]Question, 0, 3)
	for _, q := range task.Questions {
		if q.Status != "open" || len(questions) >= 3 {
			continue
		}
		q.Body = Brief(q.Body, 300)
		q.Context = Brief(q.Context, 200)
		q.Options = nil
		q.Answer = ""
		questions = append(questions, q)
	}
	task.Questions = questions
	return task
}

// A live attempt or pending review takes precedence over historical failures
// for the same worker; global attention still includes those failures.
func workerTaskPriority(status TaskStatus) int {
	if status == TaskDispatching || status == TaskRunning {
		return -2
	}
	if status == TaskReview {
		return -1
	}
	return taskPriority(status)
}

func taskPriority(status TaskStatus) int {
	switch status {
	case TaskBlocked:
		return 0
	case TaskChangesRequested:
		return 1
	case TaskFailed:
		return 2
	case TaskReview:
		return 3
	case TaskDispatching, TaskRunning:
		return 4
	case TaskQueued:
		return 5
	case TaskDone:
		return 7
	// Dismissed ranks below done on purpose: it is the weakest outcome, so a
	// worker carrying both a dismissed and any other task still shows the other
	// one. Either way it sits outside attention, which is the point — a task
	// nobody needs to act on should not ask for action.
	case TaskDismissed:
		return 8
	default:
		return 6
	}
}

// Brief is for terminal display, never for preserving data. Strip control
// characters rather than letting worker text inject terminal sequences.
func Brief(s string, limit int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return ' '
		}
		return r
	}, s)), " ")
	if chars := []rune(s); len(chars) > limit {
		return string(chars[:limit]) + "…"
	}
	return s
}

// BriefMultiline is the bounded multi-line counterpart to Brief. It keeps
// useful line breaks (collapsing runs of blank lines) for worker output while
// still stripping terminal control/format characters and bounding the result.
func BriefMultiline(s string, limit int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return '\n'
		case r == '\t':
			return ' '
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf):
			return ' '
		default:
			return r
		}
	}, s)
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			if len(out) == 0 || out[len(out)-1] == "" {
				continue
			}
			line = ""
		}
		out = append(out, line)
	}
	s = strings.TrimSpace(strings.Join(out, "\n"))
	if chars := []rune(s); len(chars) > limit {
		return string(chars[:limit]) + "…"
	}
	return s
}
