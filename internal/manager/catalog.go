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
