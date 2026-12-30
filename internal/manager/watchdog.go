package manager

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	WatchdogQuiet            = 3 * time.Minute
	WatchdogRepeat           = 10 * time.Minute
	WatchdogMax              = 3
	WatchdogTaskNoProgress   = 5 * time.Minute
	WatchdogReadStall        = time.Minute
	WatchdogSearchStall      = 2 * time.Minute
	WatchdogToolDefaultStall = 3 * time.Minute
)

// WatchdogIssueState tracks one coordination anomaly independently.
type WatchdogIssueState struct {
	Since     time.Time `json:"since,omitempty"`
	Alerts    int       `json:"alerts,omitempty"`
	LastAlert time.Time `json:"lastAlert,omitempty"`
}

// WatchdogState keeps per-issue timers and a compatibility summary for callers
// that display the most recently alerting issue.
type WatchdogState struct {
	Issues    map[string]WatchdogIssueState `json:"issues,omitempty"`
	Signature string                        `json:"signature,omitempty"`
	Since     time.Time                     `json:"since,omitempty"`
	Alerts    int                           `json:"alerts,omitempty"`
	LastAlert time.Time                     `json:"lastAlert,omitempty"`
}

type watchdogIssue struct {
	key   string
	text  string
	since time.Time
	quiet time.Duration
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func primaryActiveToolName(progress TaskProgress) string {
	var selected ToolExecutionProgress
	found := false
	for _, tool := range progress.ActiveTools {
		if !found || tool.StartedAt.Before(selected.StartedAt) || tool.StartedAt.Equal(selected.StartedAt) && tool.CallID < selected.CallID {
			selected, found = tool, true
		}
	}
	if found {
		return selected.Name
	}
	return progress.ActiveTool
}

func toolStallThreshold(name string) time.Duration {
	switch name {
	case "read", "ls":
		return WatchdogReadStall
	case "grep", "find":
		return WatchdogSearchStall
	default:
		return WatchdogToolDefaultStall
	}
}

func activeToolEntries(progress TaskProgress) map[string]ToolExecutionProgress {
	if progress.ActiveToolsSet || len(progress.ActiveTools) > 0 {
		out := make(map[string]ToolExecutionProgress, len(progress.ActiveTools))
		for key, tool := range progress.ActiveTools {
			out[key] = tool
		}
		return out
	}
	if progress.ActiveTool == "" {
		return nil
	}
	callID := progress.ActiveToolID
	if callID == "" {
		callID = progress.ActiveTool
	}
	return map[string]ToolExecutionProgress{
		callID: {
			CallID:         progress.ActiveToolID,
			Name:           progress.ActiveTool,
			StartedAt:      progress.ToolStartedAt,
			LastProgressAt: progress.LastProgressAt,
		},
	}
}

func activeToolBaseline(tool ToolExecutionProgress, progress TaskProgress) time.Time {
	baseline := tool.StartedAt
	if tool.LastProgressAt.After(baseline) {
		baseline = tool.LastProgressAt
	}
	if baseline.IsZero() && !progress.LastProgressAt.IsZero() {
		baseline = progress.LastProgressAt
	}
	if baseline.IsZero() {
		baseline = progress.ToolStartedAt
	}
	return baseline
}

// TaskActiveToolElapsed reports the oldest active tool call and how long it
// has been running. Progress heartbeats for a tool do not reset its elapsed
// display time.
func TaskActiveToolElapsed(task Task, now time.Time) (string, time.Duration) {
	var selected ToolExecutionProgress
	found := false
	for _, tool := range activeToolEntries(task.Progress) {
		if !found || tool.StartedAt.Before(selected.StartedAt) {
			selected, found = tool, true
		}
	}
	if !found || selected.StartedAt.IsZero() || now.Before(selected.StartedAt) {
		return "", 0
	}
	return selected.Name, now.Sub(selected.StartedAt)
}

// TaskStallInfo detects a running task whose active tool or whole task has
// stopped making observable progress. Heartbeat freshness is tracked
// separately by Worker.LastSeenAt and deliberately does not refresh progress.
func TaskStallInfo(task Task, now time.Time) (bool, time.Duration, string) {
	if task.Status != TaskDispatching && task.Status != TaskRunning {
		return false, 0, ""
	}
	active := activeToolEntries(task.Progress)
	var bestAge time.Duration
	var bestTool ToolExecutionProgress
	foundTool := false
	for _, tool := range active {
		name := tool.Name
		if name == "" {
			name = task.Progress.ActiveTool
		}
		baseline := activeToolBaseline(tool, task.Progress)
		if baseline.IsZero() {
			continue
		}
		age := now.Sub(baseline)
		if age < toolStallThreshold(name) {
			continue
		}
		if !foundTool || age > bestAge {
			bestAge, bestTool, foundTool = age, tool, true
		}
	}
	if foundTool {
		name := bestTool.Name
		if name == "" {
			name = task.Progress.ActiveTool
		}
		return true, bestAge, fmt.Sprintf("task %s is running but tool %s has not completed for %s; worker heartbeat is healthy",
			Brief(task.ID, 80), Brief(name, 40), bestAge.Round(time.Second))
	}
	if len(active) > 0 {
		return false, 0, ""
	}
	lastProgress := task.Progress.LastProgressAt
	if lastProgress.IsZero() {
		lastProgress = task.UpdatedAt
	}
	if lastProgress.IsZero() {
		return false, 0, ""
	}
	if age := now.Sub(lastProgress); age >= WatchdogTaskNoProgress {
		return true, age, fmt.Sprintf("task %s has made no observable progress for %s; worker is still reachable",
			Brief(task.ID, 80), age.Round(time.Second))
	}
	return false, 0, ""
}

func watchdogIssues(view WorkspaceView) []watchdogIssue {
	workerByID := make(map[string]WorkerView, len(view.Workers))
	for _, worker := range view.Workers {
		workerByID[worker.ID] = worker
	}
	keyOf := func(task Task, suffix string) string {
		return strings.Join([]string{task.ID, strconv.Itoa(task.Attempt), task.WorkerInstance, task.Assignee, suffix}, "/")
	}
	issues := make([]watchdogIssue, 0, 4)
	for _, task := range view.Tasks {
		switch task.Status {
		case TaskReview:
			issues = append(issues, watchdogIssue{
				key:  "review:" + keyOf(task, ""),
				text: "task " + Brief(task.ID, 80) + " awaits review verdict",
			})
		case TaskChangesRequested:
			issues = append(issues, watchdogIssue{
				key:  "changes:" + keyOf(task, ""),
				text: "task " + Brief(task.ID, 80) + " needs changes but was not reopened",
			})
		case TaskBlocked:
			switch task.BlockedReason {
			case "question":
				q := openBlockingQuestion(task)
				issues = append(issues, watchdogIssue{
					key:  "question:" + keyOf(task, q.ID),
					text: "task " + Brief(task.ID, 80) + " waits for the coordinator's answer",
				})
			case "dispatch_unknown", "worker_unreachable":
				issues = append(issues, watchdogIssue{
					key:  "blocked:" + keyOf(task, task.BlockedReason),
					text: "task " + Brief(task.ID, 80) + " is blocked (" + task.BlockedReason + "); inspect worker/task state before deciding the next step",
				})
			}
		case TaskDispatching, TaskRunning:
			worker, ok := workerByID[task.Assignee]
			if !ok || worker.Status == WorkerUnknown || worker.Status == WorkerFailed || worker.Status == WorkerStopped {
				state := "missing"
				if ok {
					state = string(worker.Status)
				}
				issues = append(issues, watchdogIssue{
					key:  "worker:" + string(task.Status) + ":" + keyOf(task, state),
					text: "task " + Brief(task.ID, 80) + " is " + string(task.Status) + " but worker " + Brief(task.Assignee, 80) + " is " + state,
				})
			}
			if !ok || worker.Status == WorkerUnknown || worker.Status == WorkerFailed || worker.Status == WorkerStopped {
				continue
			}
			active := activeToolEntries(task.Progress)
			if len(active) > 0 {
				keys := make([]string, 0, len(active))
				for key := range active {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				for _, toolKey := range keys {
					tool := active[toolKey]
					name := tool.Name
					if name == "" {
						name = task.Progress.ActiveTool
					}
					baseline := activeToolBaseline(tool, task.Progress)
					if baseline.IsZero() {
						continue
					}
					limit := toolStallThreshold(name)
					callKey := tool.CallID
					if callKey == "" {
						callKey = toolKey
					}
					issues = append(issues, watchdogIssue{
						key:   "tool_stalled:" + keyOf(task, callKey+"@"+strconv.FormatInt(baseline.UnixNano(), 10)),
						text:  fmt.Sprintf("task %s is running but tool %s has not completed for over %s; worker heartbeat is healthy", Brief(task.ID, 80), Brief(name, 40), limit),
						since: baseline,
						quiet: limit,
					})
				}
				continue
			}
			lastProgress := task.Progress.LastProgressAt
			if lastProgress.IsZero() {
				lastProgress = task.UpdatedAt
			}
			if !lastProgress.IsZero() {
				issues = append(issues, watchdogIssue{
					key:   "task_no_progress:" + keyOf(task, strconv.FormatInt(lastProgress.UnixNano(), 10)),
					text:  fmt.Sprintf("task %s has made no observable progress for over %s; worker is still reachable", Brief(task.ID, 80), WatchdogTaskNoProgress),
					since: lastProgress,
					quiet: WatchdogTaskNoProgress,
				})
			}
		}
	}
	if len(issues) == 0 {
		return nil
	}
	sort.Slice(issues, func(i, j int) bool { return issues[i].key < issues[j].key })
	return issues
}

func watchdogStateSummary(issues []watchdogIssue, items map[string]WatchdogIssueState) WatchdogState {
	if len(issues) == 0 {
		return WatchdogState{}
	}
	keys := make([]string, 0, len(issues))
	next := WatchdogState{
		Issues: make(map[string]WatchdogIssueState, len(issues)),
	}
	for _, issue := range issues {
		keys = append(keys, issue.key)
		item, ok := items[issue.key]
		if !ok {
			continue
		}
		next.Issues[issue.key] = item
		if next.Since.IsZero() || item.Since.Before(next.Since) {
			next.Since = item.Since
		}
		if item.Alerts > next.Alerts {
			next.Alerts = item.Alerts
		}
		if item.LastAlert.After(next.LastAlert) {
			next.LastAlert = item.LastAlert
		}
	}
	next.Signature = strings.Join(keys, "|")
	return next
}

// ObserveWatchdog records the current issue set and starts quiet clocks for
// newly seen issues without consuming any due alert.
func ObserveWatchdog(now time.Time, view WorkspaceView, state WatchdogState) WatchdogState {
	issues := watchdogIssues(view)
	if len(issues) == 0 {
		return WatchdogState{}
	}
	items := make(map[string]WatchdogIssueState, len(issues))
	for _, issue := range issues {
		item := WatchdogIssueState{}
		if state.Issues != nil {
			item = state.Issues[issue.key]
		}
		if item.Since.IsZero() {
			if !issue.since.IsZero() {
				item.Since = issue.since
			} else {
				item.Since = now
			}
		}
		items[issue.key] = item
	}
	return watchdogStateSummary(issues, items)
}

func watchdogDueIssues(now time.Time, view WorkspaceView, state WatchdogState) []watchdogIssue {
	issues := watchdogIssues(view)
	due := make([]watchdogIssue, 0, len(issues))
	for _, issue := range issues {
		item, ok := state.Issues[issue.key]
		if !ok || item.Since.IsZero() {
			continue
		}
		quiet := issue.quiet
		if quiet <= 0 {
			quiet = WatchdogQuiet
		}
		if item.Alerts < WatchdogMax && now.Sub(item.Since) >= quiet &&
			(item.LastAlert.IsZero() || now.Sub(item.LastAlert) >= WatchdogRepeat) {
			due = append(due, issue)
		}
	}
	return due
}

func watchdogAlertText(due []watchdogIssue) string {
	if len(due) == 0 {
		return ""
	}
	texts := make([]string, len(due))
	for i, issue := range due {
		texts[i] = issue.text
	}
	return "Swarm watchdog: " + strings.Join(texts, "; ") +
		". Inspect status/evidence and assign the next step, reopen, review, or explicitly close the task; do not retry an uncertain dispatch."
}

// WatchdogDue reports the current due alert text without consuming it.
func WatchdogDue(now time.Time, view WorkspaceView, state WatchdogState) string {
	observed := ObserveWatchdog(now, view, state)
	return watchdogAlertText(watchdogDueIssues(now, view, observed))
}

// AcknowledgeWatchdog consumes currently due alerts after recording their
// first-observation state. Callers invoke it only when the alert was actually
// delivered to the coordinator.
func AcknowledgeWatchdog(now time.Time, view WorkspaceView, state WatchdogState) (WatchdogState, string) {
	observed := ObserveWatchdog(now, view, state)
	due := watchdogDueIssues(now, view, observed)
	if len(due) == 0 {
		return observed, ""
	}
	items := make(map[string]WatchdogIssueState, len(observed.Issues))
	for key, item := range observed.Issues {
		items[key] = item
	}
	for _, issue := range due {
		item := items[issue.key]
		item.Alerts++
		item.LastAlert = now
		items[issue.key] = item
	}
	issues := watchdogIssues(view)
	return watchdogStateSummary(issues, items), watchdogAlertText(due)
}

// EvaluateWatchdog turns task/worker facts into a bounded "missed coordination"
// reminder. It never changes task state or retries work.
func EvaluateWatchdog(now time.Time, view WorkspaceView, state WatchdogState) (WatchdogState, string) {
	return AcknowledgeWatchdog(now, view, state)
}
