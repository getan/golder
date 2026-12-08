package manager

import "errors"

// ReviewInput exposes only bounded, redacted evidence and basic task facts.
// Approval decisions, transcripts, credentials and tool arguments are absent.
type ReviewInput struct {
	ID         string
	Attempt    int
	Status     TaskStatus
	Reason     string
	Goal       string     `json:",omitempty"`
	QuestionID string     `json:",omitempty"`
	Question   string     `json:",omitempty"`
	Evidence   []Evidence `json:",omitempty"`
}

func (in ReviewInput) StateKey() string {
	return string(in.Status) + ":" + in.Reason + ":" + in.QuestionID
}

func TaskStateKey(task Task) string {
	return string(task.Status) + ":" + Brief(task.BlockedReason, 80) + ":" + openBlockingQuestion(task).ID
}

func openBlockingQuestion(task Task) Question {
	for _, q := range task.Questions {
		if q.Status == "open" && q.Blocking {
			return q
		}
	}
	return Question{}
}

func (m *Manager) ReviewInput(id string, metadataOnly bool) (ReviewInput, bool) {
	task, ok := m.Task(id)
	if !ok || task.Status != TaskReview && task.Status != TaskBlocked {
		return ReviewInput{}, false
	}
	in := ReviewInput{ID: id, Attempt: task.Attempt, Status: task.Status, Reason: Brief(task.BlockedReason, 80)}
	if metadataOnly {
		switch in.Reason {
		case "", "question", "manager_question", "operator_required", "lease_busy", "lease_expired", "review_limit", "dispatch_unknown", "worker_unreachable", "worker_stopped":
		default:
			in.Reason = "other"
		}
	}
	question := openBlockingQuestion(task)
	in.QuestionID = question.ID
	if !metadataOnly {
		in.Goal = Brief(task.Goal, 512)
		in.Question = Brief(question.Body, 384)
		for _, ev := range task.Evidence[max(0, len(task.Evidence)-4):] {
			if ev.Redacted {
				ev.Summary = Brief(ev.Summary, 512)
				in.Evidence = append(in.Evidence, ev)
			}
		}
	}
	return in, true
}

// RecordRecommendation is not a task review verdict or a runtime approval.
func (m *Manager) RecordRecommendation(in ReviewInput, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(in.ID)
	if !ok || task.Attempt != in.Attempt || task.Status != in.Status || openBlockingQuestion(task).ID != in.QuestionID || (in.Reason != "other" && Brief(task.BlockedReason, 80) != in.Reason) {
		return errors.New("manager: review snapshot changed")
	}
	task.Recommendation = Brief(text, 1200)
	task.RecommendedAttempt = in.Attempt
	task.RecommendedState = TaskStateKey(task)
	_, err := m.appendTaskLocked(EventTaskReviewed, task)
	return err
}
