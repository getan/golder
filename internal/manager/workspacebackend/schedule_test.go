package workspacebackend

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/workerproto"
)

func TestOwnerScheduleChecksInstanceAndToolPolicy(t *testing.T) {
	b := NewWorkspaceBackend("test")
	t.Cleanup(func() { _ = b.Close() })
	calls := 0
	b.launches["worker"] = &manager.WorkerLaunch{
		AllowedTools: []string{"schedule_list"},
		OwnerSchedule: func(_ context.Context, _ manager.Worker, _ manager.ScheduleRequest) (json.RawMessage, error) {
			calls++
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	worker := manager.Worker{ID: "worker", WorkerInstance: "instance"}
	req := manager.ScheduleRequest{Subscription: manager.Subscription{TaskID: "task", Attempt: 1, WorkerInstance: "instance"}, Action: "schedule_list", Args: json.RawMessage(`{}`)}
	raw, _ := json.Marshal(req)
	if _, err := b.handleOwnerControl(t.Context(), worker, workerproto.ChannelControl, "owner.schedule", raw); err != nil || calls != 1 {
		t.Fatalf("allowed schedule = %v, calls=%d", err, calls)
	}
	req.Action = "schedule_create"
	raw, _ = json.Marshal(req)
	if _, err := b.handleOwnerControl(t.Context(), worker, workerproto.ChannelControl, "owner.schedule", raw); err == nil || calls != 1 {
		t.Fatal("action outside owner policy was accepted")
	}
	req.Action, req.WorkerInstance = "schedule_list", "replacement"
	raw, _ = json.Marshal(req)
	if _, err := b.handleOwnerControl(t.Context(), worker, workerproto.ChannelControl, "owner.schedule", raw); err == nil || calls != 1 {
		t.Fatal("request from a different worker instance was accepted")
	}
	req.WorkerInstance = "instance"
	raw, _ = json.Marshal(req)
	if _, err := b.handleOwnerControl(t.Context(), worker, workerproto.ChannelTask, "owner.schedule", raw); err == nil || calls != 1 {
		t.Fatal("schedule request on the task channel was accepted")
	}
}
