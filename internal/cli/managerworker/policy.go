package managerworker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/workerproto"
)

// ownerPermission checks the live owner policy before a worker tool call. A
// lost owner cannot silently leave a worker running with stale permissions.
func (w *worker) ownerPermission(ctx context.Context, task manager.Task) (permissions.Mode, error) {
	w.mu.Lock()
	peer := w.ownerPeer
	active := w.matches(task.ID, task.Attempt, task.WorkerInstance)
	w.mu.Unlock()
	if peer == nil || !active {
		return permissions.ReadOnly, errors.New("owner policy is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, _ := json.Marshal(manager.Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance})
	var response struct {
		Mode string `json:"mode"`
	}
	if err := peer.Call(ctx, workerproto.ChannelControl, "owner.permissions", raw, &response); err != nil {
		return permissions.ReadOnly, errors.New("owner policy is unavailable")
	}
	mode, ok := permissions.Parse(response.Mode)
	if !ok {
		return permissions.ReadOnly, errors.New("owner policy is invalid")
	}
	return mode, nil
}

func (w *worker) checkOwnerPermission(ctx context.Context, task manager.Task, initial permissions.Mode) error {
	mode, err := w.ownerPermission(ctx, task)
	if err != nil || mode < initial {
		return errors.New("owner session is unavailable or permissions became stricter")
	}
	return nil
}
