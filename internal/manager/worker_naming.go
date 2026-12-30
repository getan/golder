package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	workerNameLimit = 48
	// taskNameSlugLimit leaves room for the task hash used when a goal repeats
	// or collides with an existing worker name.
	taskNameSlugLimit = 32
)

// taskWorkerName derives a brand-new display name from a new task rather than
// carrying a suffix from the worker's previous role. It prefers a readable slug
// from the goal and falls back to the task hash when the goal has no ASCII
// words (for example a non-English goal).
func taskWorkerNameBase(task Task) string {
	text := taskNameText(task.Goal)
	var b strings.Builder
	pendingDash := false
	for _, r := range strings.ToLower(text) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingDash && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingDash = false
			b.WriteRune(r)
		} else {
			pendingDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return ""
	}
	if reservedBoardNames[strings.ToLower(slug)] {
		slug = "worker-" + slug
	}
	if len(slug) > taskNameSlugLimit {
		slug = strings.TrimRight(slug[:taskNameSlugLimit], "-_")
	}
	return slug
}

func taskNameText(goal string) string {
	follow, objective, first := "", "", ""
	for _, raw := range strings.Split(goal, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if follow == "" && strings.HasPrefix(lower, "follow-up:") {
			follow = strings.TrimSpace(line[len("follow-up:"):])
		}
		if objective == "" && strings.HasPrefix(lower, "objective:") {
			objective = strings.TrimSpace(line[len("objective:"):])
		}
		if first == "" && !strings.HasPrefix(line, "[") {
			first = line
		}
	}
	if follow != "" {
		return follow
	}
	if objective != "" {
		return objective
	}
	if first != "" {
		return first
	}
	return goal
}

func taskNameHash(taskID string) string {
	sum := sha256.Sum256([]byte(taskID))
	return hex.EncodeToString(sum[:4])
}

func nameWithSuffix(base, suffix string) string {
	if base == "" {
		base = "task"
	}
	tail := "-" + suffix
	maxBase := workerNameLimit - len(tail)
	if maxBase < 1 {
		return ""
	}
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-_")
	}
	if base == "" {
		base = "task"
	}
	return base + tail
}

func (m *Manager) workerNameTakenLocked(name, exceptID string) bool {
	if m.creating[strings.ToLower(name)] {
		return true
	}
	for _, prior := range m.registry.List() {
		if prior.ID != exceptID && strings.EqualFold(prior.Name, name) {
			return true
		}
	}
	return false
}

func (m *Manager) workerHasPriorAssignmentLocked(workerID, currentTaskID string) bool {
	for _, prior := range m.tasks.List() {
		if prior.ID == currentTaskID {
			continue
		}
		if prior.Assignee == workerID && prior.Attempt > 0 {
			return true
		}
	}
	return false
}

func (m *Manager) automaticWorkerNameForTaskLocked(task Task, worker Worker) (string, error) {
	base := taskWorkerNameBase(task)
	hash := taskNameHash(task.ID)
	if base != "" && !strings.EqualFold(base, worker.Name) && !m.workerNameTakenLocked(base, worker.ID) {
		if err := validateWorkerName(base); err == nil {
			return base, nil
		}
	}
	stem := base
	if stem == "" {
		stem = "task"
	}
	for attempt := 0; attempt < 32; attempt++ {
		suffix := hash
		if attempt > 0 {
			suffix = fmt.Sprintf("%s-%d", hash, attempt)
		}
		candidate := nameWithSuffix(stem, suffix)
		if candidate == "" {
			continue
		}
		if validateWorkerName(candidate) != nil || m.workerNameTakenLocked(candidate, worker.ID) {
			continue
		}
		return candidate, nil
	}
	return "", errors.New("manager: could not derive a unique worker name for the new task")
}

// autoNameWorkerForTaskLocked gives a reused worker a brand-new display name
// derived from the new task. The stable worker ID, instance, task history and
// workspace do not change. An explicit rename supplied just before assignment
// (NameFresh) is kept as the chosen name, and retries of the same task keep the
// name already selected for that task.
func (m *Manager) autoNameWorkerForTaskLocked(ctx context.Context, task Task, worker Worker) (Worker, bool, error) {
	if worker.NameForTask == task.ID {
		return worker, false, nil
	}
	hasPrior := m.workerHasPriorAssignmentLocked(worker.ID, task.ID)
	renamed := worker
	renamed.NameFresh = false
	renamed.NameForTask = task.ID
	if hasPrior && !worker.NameFresh {
		candidate, err := m.automaticWorkerNameForTaskLocked(task, worker)
		if err != nil {
			return worker, false, err
		}
		renamed.Name = candidate
		if renamer, ok := m.backend.(interface {
			RenameWorker(context.Context, Worker, string) error
		}); ok {
			if err := renamer.RenameWorker(ctx, renamed, candidate); err != nil {
				return worker, false, err
			}
		}
		return renamed, true, nil
	}
	return renamed, false, nil
}

// restoreWorkerIdentityLocked reverts an automatic rename (including the pane
// label) and restores the worker's prior registry record. active is the worker
// value that may have been renamed even when registry persistence had not yet
// succeeded.
func (m *Manager) restoreWorkerIdentityLocked(ctx context.Context, prior, active Worker) error {
	var renameErr error
	if active.Name != prior.Name && active.WorkerInstance == prior.WorkerInstance {
		if renamer, ok := m.backend.(interface {
			RenameWorker(context.Context, Worker, string) error
		}); ok {
			if err := renamer.RenameWorker(ctx, active, prior.Name); err != nil {
				renameErr = fmt.Errorf("manager: restore worker display name: %w", err)
			}
		}
	}
	if renameErr != nil {
		statusErr := m.registry.setStatus(ctx, prior.ID, prior.Status)
		return errors.Join(renameErr, statusErr)
	}
	return m.registry.restore(prior)
}
