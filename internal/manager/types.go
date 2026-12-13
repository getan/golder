// Package manager implements the Golder manager control plane: worker
// registry, task lifecycle, review/Q&A, repository leases and worker
// creation/destruction. Transport adapters live behind Backend.
package manager

import (
	"encoding/json"
	"time"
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
	WorkerReasonStaleHeartbeat       = "stale_heartbeat"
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
	ID             string       `json:"id"`
	Name           string       `json:"name,omitempty"`
	Workspace      string       `json:"workspace"`
	PaneID         string       `json:"paneId"`
	ConversationID string       `json:"conversationId"`
	WorkerInstance string       `json:"workerInstance"`
	SessionID      string       `json:"sessionId"`
	Project        string       `json:"project"`
	Provider       string       `json:"provider"`
	Model          string       `json:"model"`
	Thinking       string       `json:"thinking"`
	Role           string       `json:"role"`
	Capabilities   []string     `json:"capabilities"`
	Status         WorkerStatus `json:"status"`
	Reason         string       `json:"reason,omitempty"`
	LastError      string       `json:"lastError,omitempty"`
	PID            int          `json:"pid,omitempty"`
	Template       string       `json:"template,omitempty"`
	GWPSocket      string       `json:"gwpSocket,omitempty"`
	GWPTokenFile   string       `json:"gwpTokenFile,omitempty"`
	StartedAt      time.Time    `json:"startedAt"`
	LastSeenAt     time.Time    `json:"lastSeenAt"`
}

type CreateWorkerRequest struct {
	Name         string   `json:"name"`
	Template     string   `json:"template,omitempty"`
	Workspace    string   `json:"workspace,omitempty"`
	Project      string   `json:"project"`
	Provider     string   `json:"provider"`
	Model        string   `json:"model"`
	Thinking     string   `json:"thinking,omitempty"`
	Role         string   `json:"role,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

type CreateTaskRequest struct {
	Goal     string `json:"goal"`
	Assignee string `json:"assignee,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Mode     string `json:"mode,omitempty"` // read or write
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
	Verdict           string   `json:"verdict"`
	Attempt           int      `json:"attempt,omitempty"`
	Comments          []string `json:"comments,omitempty"`
	RequestedEvidence []string `json:"requestedEvidence,omitempty"`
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

type TaskProgress struct {
	Step         string       `json:"step"`
	LastTool     string       `json:"lastTool,omitempty"`
	FilesChanged []FileChange `json:"filesChanged,omitempty"`
	Tests        string       `json:"tests,omitempty"`
	Tokens       int          `json:"tokens,omitempty"`
}

func (p *TaskProgress) Merge(update TaskProgress) {
	if update.Step != "" {
		p.Step = update.Step
	}
	if update.LastTool != "" {
		p.LastTool = update.LastTool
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
	ID                 string            `json:"id"`
	Goal               string            `json:"goal"`
	Assignee           string            `json:"assignee,omitempty"`
	Attempt            int               `json:"attempt"`
	WorkerInstance     string            `json:"workerInstance,omitempty"`
	SessionID          string            `json:"sessionId,omitempty"`
	RunID              string            `json:"runId,omitempty"`
	Status             TaskStatus        `json:"status"`
	BlockedReason      string            `json:"blockedReason,omitempty"`
	Failure            *TaskFailure      `json:"failure,omitempty"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
	WriteScope         WriteScope        `json:"writeScope"`
	PathGrants         []PathGrant       `json:"pathGrants,omitempty"`
	Progress           TaskProgress      `json:"progress"`
	Evidence           []Evidence        `json:"evidence,omitempty"`
	Review             Review            `json:"review"`
	ReviewHistory      []Review          `json:"reviewHistory,omitempty"`
	Advice             []Advice          `json:"advice,omitempty"`
	Questions          []Question        `json:"questions,omitempty"`
	Explanations       []Explanation     `json:"explanations,omitempty"`
	WorkerCursors      map[string]uint64 `json:"workerCursors,omitempty"`
	ReplayGap          bool              `json:"replayGap,omitempty"`
	Recommendation     string            `json:"recommendation,omitempty"`
	RecommendedAttempt int               `json:"recommendedAttempt,omitempty"`
	RecommendedState   string            `json:"recommendedState,omitempty"`
}

type EventKind string

const (
	EventWorkerCreated        EventKind = "worker.created"
	EventWorkerStarted        EventKind = "worker.started"
	EventWorkerStopped        EventKind = "worker.stopped"
	EventWorkerDestroyed      EventKind = "worker.destroyed"
	EventTaskCreated          EventKind = "task.created"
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
	case EventTaskReview, EventTaskBlocked, EventWorkerQuestion:
		return true
	default:
		return false
	}
}
