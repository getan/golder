// Package manager implements the Golder manager control plane: worker
// registry, task lifecycle, review/Q&A, repository leases and worker
// creation/destruction. Transport adapters live behind Backend.
package manager

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

type WorkerStatus string

const (
	WorkerStarting  WorkerStatus = "starting"
	WorkerReady     WorkerStatus = "ready"
	WorkerBusy      WorkerStatus = "busy"
	WorkerIdle      WorkerStatus = "idle"
	WorkerStopping  WorkerStatus = "stopping"
	WorkerStopped   WorkerStatus = "stopped"
	WorkerFailed    WorkerStatus = "failed"
	WorkerUnknown   WorkerStatus = "unknown"
	WorkerDestroyed WorkerStatus = "destroyed"
)

// Worker reasons qualify a status instead of overloading WorkerUnknown: a
// worker that has not finished its handshake is starting/hello_pending, not
// lost, and a worker whose control endpoint cannot be reached names the link
// that failed.
const (
	WorkerReasonHelloPending         = "hello_pending"
	WorkerReasonWorkspaceUnreachable = "workspace_unreachable"
	WorkerReasonGWPUnreachable       = "gwp_unreachable"
	WorkerReasonProcessExited        = "process_exited"
	WorkerReasonPaneMissing          = "pane_missing"
	WorkerReasonStaleHeartbeat       = "stale_heartbeat"
)

// WorkerHeartbeatStaleAfter is the freshness window for a reusable worker's
// registry heartbeat. A stale reusable worker is kept for inspection but is not
// dispatchable until a probe refreshes it.
const WorkerHeartbeatStaleAfter = 10 * time.Second

// ProviderReadiness is the last authenticated local configuration check, not a
// network health probe. An absent value is unknown and is never dispatchable.
type ProviderReadiness string

const (
	ProviderReady    ProviderReadiness = "ready"
	ProviderNotReady ProviderReadiness = "not_ready"
)

// FailureCode classifies a terminal task failure so a caller can decide whether
// retrying is safe without reading a transcript.
type FailureCode string

const (
	FailureProviderUnreachable FailureCode = "provider_unreachable"
	FailureAuthentication      FailureCode = "authentication_failed"
	FailureRateLimited         FailureCode = "rate_limited"
	FailureModelNotFound       FailureCode = "model_not_found"
	FailureInvalidRequest      FailureCode = "invalid_request"
	FailureOperatorRequired    FailureCode = "operator_required"
	FailureCleanup             FailureCode = "cleanup_incomplete"
	FailureTaskRuntime         FailureCode = "task_runtime_failed"
)

// TaskFailure is the structured reason a task ended failed. Message is bounded
// and must already be redacted by the reporter.
type TaskFailure struct {
	Code      FailureCode `json:"code"`
	Message   string      `json:"message"`
	Source    string      `json:"source"`
	Retryable bool        `json:"retryable"`
	Attempt   int         `json:"attempt"`
	CreatedAt time.Time   `json:"createdAt"`
}

// Worker is one agent pane, not a whole workspace.
type Worker struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// NameFresh means an explicit rename was supplied for the upcoming
	// assignment and must be kept instead of auto-derived again. NameForTask
	// fences retries of the same task and lets a new task derive a fresh name.
	NameFresh      bool              `json:"nameFresh,omitempty"`
	NameForTask    string            `json:"nameForTask,omitempty"`
	Workspace      string            `json:"workspace"`
	PaneID         string            `json:"paneId"`
	ConversationID string            `json:"conversationId"`
	WorkerInstance string            `json:"workerInstance"`
	SessionID      string            `json:"sessionId"`
	Project        string            `json:"project"`
	Provider       string            `json:"provider"`
	Model          string            `json:"model"`
	Thinking       string            `json:"thinking"`
	PermissionMode string            `json:"permissionMode,omitempty"`
	Role           string            `json:"role"`
	Capabilities   []string          `json:"capabilities"`
	Status         WorkerStatus      `json:"status"`
	ProviderState  ProviderReadiness `json:"providerReadiness,omitempty"`
	ProviderIssue  string            `json:"providerIssue,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	LastError      string            `json:"lastError,omitempty"`
	PID            int               `json:"pid,omitempty"`
	Template       string            `json:"template,omitempty"`
	GWPSocket      string            `json:"gwpSocket,omitempty"`
	GWPTokenFile   string            `json:"gwpTokenFile,omitempty"`
	// WorkspaceMode records whether this worker shares the owner project or
	// owns a dedicated git worktree. Worktree metadata is informational for
	// the coordinator and UI; the worker's Project is already the real path.
	WorkspaceMode     string    `json:"workspaceMode,omitempty"`
	Worktree          string    `json:"worktree,omitempty"`
	WorktreeBranch    string    `json:"worktreeBranch,omitempty"`
	WorktreeBase      string    `json:"worktreeBase,omitempty"`
	WorktreeGitDir    string    `json:"worktreeGitDir,omitempty"`
	WorktreeCommonDir string    `json:"worktreeCommonDir,omitempty"`
	WorktreeSource    string    `json:"worktreeSourceProject,omitempty"`
	StartedAt         time.Time `json:"startedAt"`
	LastSeenAt        time.Time `json:"lastSeenAt"`
}

// Dispatchable is the single admission predicate shared by projections and
// dispatch. A reachable process is not necessarily configured or idle.
func (w Worker) Dispatchable() bool {
	return w.GWPSocket != "" && w.GWPTokenFile != "" && w.ProviderState == ProviderReady &&
		(w.Status == WorkerReady || w.Status == WorkerIdle)
}

func (w Worker) HeartbeatStale(now time.Time) bool {
	return !w.LastSeenAt.IsZero() && now.Sub(w.LastSeenAt) >= WorkerHeartbeatStaleAfter
}

func (w Worker) DispatchableAt(now time.Time) bool {
	return w.Dispatchable() && !w.HeartbeatStale(now)
}

// WorkerLaunch is an ephemeral bootstrap payload. It is sent only over the
// authenticated worker control channel and is never persisted in a task or
// registry record. ProviderEnv is a provider-specific allowlist, not a shell
// environment; neither it nor APIKey is copied into the worker's os.Environ.
type WorkerLaunch struct {
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	BaseURL      string            `json:"baseUrl,omitempty"`
	Protocol     string            `json:"protocol,omitempty"`
	Thinking     string            `json:"thinking,omitempty"`
	APIKey       string            `json:"apiKey,omitempty"`
	ProviderEnv  map[string]string `json:"providerEnv,omitempty"`
	ProxyURL     string            `json:"proxyUrl,omitempty"`
	AllowedTools []string          `json:"allowedTools"`
	Permissions  string            `json:"permissions"`
	Sandbox      string            `json:"sandbox"`
	// ResolveAPIKey remains in the owner process and can refresh an OAuth
	// credential before a later task. It is never encoded into the bootstrap.
	ResolveAPIKey      func(context.Context) string `json:"-"`
	ResolvePermissions func() string                `json:"-"`
	// OwnerSchedule handles worker-scoped reminders in the owning conversation.
	// It is a local callback, never sent with the worker bootstrap.
	OwnerSchedule func(context.Context, Worker, ScheduleRequest) (json.RawMessage, error) `json:"-"`
}

// ScheduleRequest binds a worker reminder operation to one task attempt.
type ScheduleRequest struct {
	Subscription
	Action string          `json:"action"`
	Args   json.RawMessage `json:"args"`
}

func (WorkerLaunch) String() string   { return "[worker launch configuration]" }
func (WorkerLaunch) GoString() string { return "[worker launch configuration]" }

// PermitsAnonymous avoids treating a keyless local inference endpoint as a
// missing credential. Remote gateways still need an explicit credential.
func (l WorkerLaunch) PermitsAnonymous() bool {
	if l.Provider == "ollama" {
		return true
	}
	u, err := url.Parse(l.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type CreateWorkerRequest struct {
	Name          string        `json:"name"`
	Template      string        `json:"template,omitempty"`
	Workspace     string        `json:"workspace,omitempty"`
	Project       string        `json:"project"`
	Provider      string        `json:"provider"`
	Model         string        `json:"model"`
	Thinking      string        `json:"thinking,omitempty"`
	Role          string        `json:"role,omitempty"`
	Capabilities  []string      `json:"capabilities,omitempty"`
	WorkspaceMode string        `json:"workspaceMode,omitempty"`
	Launch        *WorkerLaunch `json:"-"`
	// RequireNewWorkspace prevents a fresh swarm from adopting an existing
	// workspace that merely happens to have the same generated name.
	RequireNewWorkspace bool `json:"-"`
}

type CreateTaskRequest struct {
	Goal          string   `json:"goal"`
	Assignee      string   `json:"assignee,omitempty"`
	Repo          string   `json:"repo,omitempty"`
	Mode          string   `json:"mode,omitempty"` // read or write
	BoardNotes    []string `json:"-"`
	WorkspaceNote string   `json:"-"`
}

type ProgressRequest struct {
	TaskID         string       `json:"taskId"`
	Attempt        int          `json:"attempt"`
	WorkerInstance string       `json:"workerInstance"`
	RunID          string       `json:"runId,omitempty"`
	Progress       TaskProgress `json:"progress"`
}

type EvidenceRequest struct {
	TaskID         string   `json:"taskId"`
	Attempt        int      `json:"attempt"`
	WorkerInstance string   `json:"workerInstance"`
	Evidence       Evidence `json:"evidence"`
}

type ReviewRequest struct {
	Verdict           string    `json:"verdict"`
	Attempt           int       `json:"attempt,omitempty"`
	WorkerInstance    string    `json:"workerInstance,omitempty"`
	ExpectedUpdatedAt time.Time `json:"expectedUpdatedAt,omitempty"`
	Comments          []string  `json:"comments,omitempty"`
	RequestedEvidence []string  `json:"requestedEvidence,omitempty"`
}

type QuestionRequest struct {
	ID             string    `json:"id,omitempty"`
	TaskID         string    `json:"taskId"`
	Attempt        int       `json:"attempt"`
	WorkerInstance string    `json:"workerInstance"`
	Body           string    `json:"body"`
	Options        []string  `json:"options,omitempty"`
	Blocking       bool      `json:"blocking"`
	Urgency        string    `json:"urgency,omitempty"`
	Context        string    `json:"contextSummary,omitempty"`
	ExpiresAt      time.Time `json:"expiresAt,omitempty"`
}

type AnswerRequest struct {
	TaskID         string `json:"taskId"`
	QuestionID     string `json:"questionId"`
	Answer         string `json:"answer"`
	Reject         bool   `json:"reject,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	WorkerInstance string `json:"workerInstance,omitempty"`
}

type TaskStatus string

const (
	TaskQueued           TaskStatus = "queued"
	TaskDispatching      TaskStatus = "dispatching"
	TaskRunning          TaskStatus = "running"
	TaskBlocked          TaskStatus = "blocked"
	TaskReview           TaskStatus = "review"
	TaskChangesRequested TaskStatus = "changes_requested"
	TaskDone             TaskStatus = "done"
	TaskFailed           TaskStatus = "failed"
	// TaskDismissed is a terminal state for a task that needs no decision: its
	// worker is gone, so there is nothing left to review or retry. It exists
	// because failed had no exit at all — it stayed in view attention forever,
	// and destroying a worker forced its active tasks into exactly that state.
	//
	// This is deliberately not a verdict. Review failed work, or dismiss it;
	// dismissing discards the outcome without pretending it passed.
	TaskDismissed TaskStatus = "dismissed"
)

type WriteScope struct {
	Repo           string    `json:"repo"`
	Mode           string    `json:"mode"` // read or write
	LeaseID        string    `json:"leaseId,omitempty"`
	LeaseExpiresAt time.Time `json:"leaseExpiresAt,omitempty"`
}

// ToolExecutionProgress tracks one in-flight tool call. Parallel tool calls
// keep distinct entries so a stuck call is not masked by progress in another.
type ToolExecutionProgress struct {
	CallID         string    `json:"callId,omitempty"`
	Name           string    `json:"name"`
	StartedAt      time.Time `json:"startedAt"`
	LastProgressAt time.Time `json:"lastProgressAt,omitempty"`
}

type TaskProgress struct {
	Step           string                           `json:"step"`
	LastTool       string                           `json:"lastTool,omitempty"`
	ActiveTool     string                           `json:"activeTool,omitempty"`
	ActiveToolID   string                           `json:"activeToolId,omitempty"`
	ToolStartedAt  time.Time                        `json:"toolStartedAt,omitempty"`
	LastProgressAt time.Time                        `json:"lastProgressAt,omitempty"`
	ActiveTools    map[string]ToolExecutionProgress `json:"activeTools,omitempty"`
	ActiveToolsSet bool                             `json:"activeToolsSet,omitempty"`
	OutputTail     string                           `json:"outputTail,omitempty"`
	FilesChanged   []FileChange                     `json:"filesChanged,omitempty"`
	Tests          string                           `json:"tests,omitempty"`
	Tokens         int                              `json:"tokens,omitempty"`
	Usage          agentcore.TokenTotals            `json:"usage,omitempty"`
}

func (p *TaskProgress) Merge(update TaskProgress) {
	if update.Step != "" {
		p.Step = update.Step
	}
	if update.LastTool != "" {
		p.LastTool = update.LastTool
	}
	if update.ActiveTool != "" {
		p.ActiveTool = update.ActiveTool
		p.ActiveToolID = update.ActiveToolID
		p.ToolStartedAt = update.ToolStartedAt
	}
	if update.ActiveToolsSet {
		p.ActiveToolsSet = true
		if update.ActiveTools == nil {
			p.ActiveTools = nil
		} else {
			p.ActiveTools = maps.Clone(update.ActiveTools)
		}
		if update.ActiveTool == "" {
			p.ActiveTool, p.ActiveToolID, p.ToolStartedAt = "", "", time.Time{}
		}
	}
	if !update.LastProgressAt.IsZero() && update.LastProgressAt.After(p.LastProgressAt) {
		p.LastProgressAt = update.LastProgressAt
	}
	if update.OutputTail != "" {
		p.OutputTail = update.OutputTail
	}
	if len(update.FilesChanged) != 0 {
		p.FilesChanged = update.FilesChanged
	}
	if update.Tests != "" {
		p.Tests = update.Tests
	}
	if update.Tokens > 0 {
		p.Tokens = update.Tokens
	}
	if update.Usage.Responses+update.Usage.MissingResponses > 0 && update.Usage.Responses+update.Usage.MissingResponses >= p.Usage.Responses+p.Usage.MissingResponses {
		p.Usage.InputTokens = max(p.Usage.InputTokens, update.Usage.InputTokens)
		p.Usage.OutputTokens = max(p.Usage.OutputTokens, update.Usage.OutputTokens)
		p.Usage.CacheReadTokens = max(p.Usage.CacheReadTokens, update.Usage.CacheReadTokens)
		p.Usage.CacheWriteTokens = max(p.Usage.CacheWriteTokens, update.Usage.CacheWriteTokens)
		p.Usage.Responses = update.Usage.Responses
		p.Usage.MissingResponses = update.Usage.MissingResponses
	}
	if update.Usage.ContextWindow > 0 {
		p.Usage.ContextTokens = update.Usage.ContextTokens
		p.Usage.ContextWindow = update.Usage.ContextWindow
	}
}

type FileChange struct {
	Path       string  `json:"path"`
	Source     string  `json:"source"`
	Confidence float64 `json:"confidence"`
}

type Evidence struct {
	Kind      string    `json:"kind"`
	Summary   string    `json:"summary"`
	Source    string    `json:"source"`
	Redacted  bool      `json:"redacted"`
	CreatedAt time.Time `json:"createdAt"`
}

type Review struct {
	Verdict           string    `json:"verdict"`
	By                string    `json:"by"`
	Round             int       `json:"round"`
	MaxRounds         int       `json:"maxRounds"`
	Comments          []string  `json:"comments,omitempty"`
	RequestedEvidence []string  `json:"requestedEvidence,omitempty"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

type Question struct {
	ID         string    `json:"id"`
	Body       string    `json:"body"`
	Options    []string  `json:"options,omitempty"`
	Blocking   bool      `json:"blocking"`
	Urgency    string    `json:"urgency,omitempty"`
	Context    string    `json:"contextSummary,omitempty"`
	Status     string    `json:"status"` // open, answered, rejected, expired
	AskedBy    string    `json:"askedBy"`
	Answer     string    `json:"answer,omitempty"`
	AnsweredBy string    `json:"answeredBy,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	ExpiresAt  time.Time `json:"expiresAt,omitempty"`
}

type Explanation struct {
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
}

type Advice struct {
	Kind      string    `json:"kind"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
}

type Task struct {
	ID string `json:"id"`
	// BigTaskID groups tasks created during one coordinator run/turn (and
	// scheduled follow-ups that inherit their origin) into one Board block.
	BigTaskID   string `json:"bigTaskId,omitempty"`
	BigTaskGoal string `json:"bigTaskGoal,omitempty"`
	Goal        string `json:"goal"`
	Assignee    string `json:"assignee,omitempty"`
	// WorkerName snapshots the display name selected for this task attempt; a
	// reused worker can be renamed for a later task without rewriting history.
	WorkerName         string                           `json:"workerName,omitempty"`
	Attempt            int                              `json:"attempt"`
	WorkerInstance     string                           `json:"workerInstance,omitempty"`
	SessionID          string                           `json:"sessionId,omitempty"`
	RunID              string                           `json:"runId,omitempty"`
	Status             TaskStatus                       `json:"status"`
	BlockedReason      string                           `json:"blockedReason,omitempty"`
	Failure            *TaskFailure                     `json:"failure,omitempty"`
	CreatedAt          time.Time                        `json:"createdAt"`
	UpdatedAt          time.Time                        `json:"updatedAt"`
	WriteScope         WriteScope                       `json:"writeScope"`
	PathGrants         []PathGrant                      `json:"pathGrants,omitempty"`
	WorktreeGrants     []PathGrant                      `json:"worktreeGrants,omitempty"`
	Progress           TaskProgress                     `json:"progress"`
	UsageByWorker      map[string]agentcore.TokenTotals `json:"usageByWorker,omitempty"`
	Evidence           []Evidence                       `json:"evidence,omitempty"`
	Review             Review                           `json:"review"`
	ReviewHistory      []Review                         `json:"reviewHistory,omitempty"`
	Advice             []Advice                         `json:"advice,omitempty"`
	Questions          []Question                       `json:"questions,omitempty"`
	Explanations       []Explanation                    `json:"explanations,omitempty"`
	WorkerCursors      map[string]uint64                `json:"workerCursors,omitempty"`
	ReplayGap          bool                             `json:"replayGap,omitempty"`
	Recommendation     string                           `json:"recommendation,omitempty"`
	RecommendedAttempt int                              `json:"recommendedAttempt,omitempty"`
	RecommendedState   string                           `json:"recommendedState,omitempty"`
	BoardNotes         []string                         `json:"boardNotes,omitempty"`
	WorkspaceNote      string                           `json:"workspaceNote,omitempty"`
	WorktreeDiff       string                           `json:"worktreeDiff,omitempty"`
	WorktreeSnapshot   WorktreeSnapshot                 `json:"worktreeSnapshot,omitempty"`
}

func (task *Task) accumulateUsage(update agentcore.TokenTotals) {
	if task.Assignee == "" || update.Responses+update.MissingResponses == 0 {
		return
	}
	if task.UsageByWorker == nil {
		task.UsageByWorker = make(map[string]agentcore.TokenTotals)
	}
	total := task.UsageByWorker[task.Assignee]
	total.AddSnapshotDelta(task.Progress.Usage, update)
	task.UsageByWorker[task.Assignee] = total
}

type EventKind string

const (
	EventWorkerCreated        EventKind = "worker.created"
	EventWorkerStarted        EventKind = "worker.started"
	EventWorkerStopped        EventKind = "worker.stopped"
	EventWorkerDestroyed      EventKind = "worker.destroyed"
	EventTaskCreated          EventKind = "task.created"
	EventTaskDispatching      EventKind = "task.dispatching"
	EventTaskAssigned         EventKind = "task.assigned"
	EventTaskDispatchRejected EventKind = "task.dispatch_rejected"
	EventTaskProgress         EventKind = "task.progress"
	EventTaskBlocked          EventKind = "task.blocked"
	EventTaskEvidence         EventKind = "task.evidence"
	EventTaskReview           EventKind = "task.review"
	EventTaskReviewed         EventKind = "task.reviewed"
	EventTaskAdvice           EventKind = "task.advice"
	EventTaskChangesRequested EventKind = "task.changes_requested"
	EventTaskDone             EventKind = "task.done"
	EventTaskFailed           EventKind = "task.failed"
	EventTaskDismissed        EventKind = "task.dismissed"
	EventWorkerQuestion       EventKind = "worker.question"
	EventWorkerExplanation    EventKind = "worker.explanation"
	EventWorkerAnswer         EventKind = "worker.answer"
	EventManagerQuestion      EventKind = "manager.question"
	EventManagerAnswer        EventKind = "manager.answer"
)

type Event struct {
	Seq      uint64          `json:"seq"`
	Time     time.Time       `json:"time"`
	Kind     EventKind       `json:"kind"`
	TaskID   string          `json:"taskId,omitempty"`
	WorkerID string          `json:"workerId,omitempty"`
	Attempt  int             `json:"attempt,omitempty"`
	Instance string          `json:"workerInstance,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

func (e Event) WakesManager() bool {
	switch e.Kind {
	case EventTaskReview, EventTaskBlocked, EventTaskFailed, EventWorkerQuestion:
		return true
	default:
		return false
	}
}
