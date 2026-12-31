package manager

import (
	"fmt"
	"strings"
)

// WorkerEffectiveMode is the task mode a worker inherits when assign omits an
// explicit mode. Worktrees require write access; otherwise template and
// capability metadata decide. Untemplated legacy workers default to the coding
// template's write mode.
func WorkerEffectiveMode(worker Worker) string {
	if worker.WorkspaceMode == WorkspaceModeWorktree {
		return "write"
	}
	if strings.EqualFold(strings.TrimSpace(worker.Template), "read-only") {
		return "read"
	}
	for _, capability := range worker.Capabilities {
		if strings.EqualFold(strings.TrimSpace(capability), "write") {
			return "write"
		}
	}
	if strings.EqualFold(strings.TrimSpace(worker.Template), "coding") {
		return "write"
	}
	if worker.Template == "" && len(worker.Capabilities) == 0 {
		return "write"
	}
	return "read"
}

// workerModeMetadataMissing identifies pre-template records. They default to
// write when mode is omitted, but keep accepting explicit read or write because
// their historical capability was not recorded.
func workerModeMetadataMissing(worker Worker) bool {
	return worker.WorkspaceMode != WorkspaceModeWorktree && worker.Template == "" && len(worker.Capabilities) == 0
}

// ResolveWorkerTaskMode resolves an omitted task mode from the worker and
// rejects an explicit mode that contradicts the worker's capability. In
// particular, a read task on a coding/worktree worker is refused rather than
// recorded as read while the worker can still write.
func ResolveWorkerTaskMode(worker Worker, requested string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	effective := WorkerEffectiveMode(worker)
	if requested == "" {
		return effective, nil
	}
	if requested != "read" && requested != "write" {
		return "", fmt.Errorf("manager: invalid task mode %q", requested)
	}
	if workerModeMetadataMissing(worker) {
		return requested, nil
	}
	ref := worker.Name
	if ref == "" {
		ref = worker.ID
	}
	if requested == "write" && effective != "write" {
		return "", fmt.Errorf("manager: worker %s is read-only; write task is not permitted", ref)
	}
	if requested == "read" && effective == "write" {
		return "", fmt.Errorf("manager: worker %s is write-capable (%s/%s); assign a write task or use a read-only worker", ref, worker.Template, worker.WorkspaceMode)
	}
	return requested, nil
}
