package manager

import (
	"errors"
	"path/filepath"
	"time"
)

// ReadView reads the last durable task and registry projection without taking
// the writer lease, probing workers, or creating state files.
func ReadView(root string, now time.Time) (WorkspaceView, error) {
	if root == "" {
		return WorkspaceView{}, errors.New("manager: state directory is unavailable")
	}
	workers, err := OpenRegistry(filepath.Join(root, "workers.json"))
	if err != nil {
		return WorkspaceView{}, err
	}
	tasks, err := OpenTaskStore(filepath.Join(root, "tasks.jsonl"), filepath.Join(root, "tasks.snapshot.json"))
	if err != nil {
		return WorkspaceView{}, err
	}
	return ProjectView(workers.List(), tasks.List(), now), nil
}

// ReadTasks returns the full task records without taking the writer lease.
//
// ReadView is not enough for a caller that wants evidence: the projection keeps
// only what a row displays. This reads the same store with the same read-only
// open, so it can run while a manager owns the session — which is exactly when an
// operator wants to look at a task without interrupting the manager.
func ReadTasks(root string) ([]Task, error) {
	if root == "" {
		return nil, errors.New("manager: state directory is unavailable")
	}
	tasks, err := OpenTaskStore(filepath.Join(root, "tasks.jsonl"), filepath.Join(root, "tasks.snapshot.json"))
	if err != nil {
		return nil, err
	}
	return tasks.List(), nil
}
