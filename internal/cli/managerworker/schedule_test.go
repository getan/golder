package managerworker

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/workerproto"
)

func TestWorkerScheduleUsesAuthenticatedOwnerControl(t *testing.T) {
	w := newTestWorker()
	w.token = "schedule-test"
	client, server := net.Pipe()
	serverDone := make(chan struct{})
	go func() { w.serveConn(server); close(serverDone) }()
	session, err := workerproto.NewClientSessionWithToken(client, w.token)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan manager.ScheduleRequest, 1)
	parent := workerproto.NewPeer(session, workerproto.HandlerFunc(func(_ context.Context, channel workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
		if channel != workerproto.ChannelControl || method != "owner.schedule" {
			t.Errorf("unexpected owner request: %s", method)
		}
		var req manager.ScheduleRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		requests <- req
		return json.Marshal(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("scheduled")}})
	}))
	go parent.Serve()
	defer func() { _ = parent.Close(); <-serverDone }()
	result := make(chan error, 1)
	w.runTask = func(ctx context.Context, _ manager.Task, _ bool) {
		tool := &workerScheduleTool{worker: w, template: agenttool.ScheduleTools(agenttool.NewSchedule())[0]}
		got, err := tool.Execute(ctx, "call", json.RawMessage(`{"prompt":"check","every_seconds":300}`), nil)
		if err == nil && agentcore.ContentToText(got.Content) != "scheduled" {
			t.Errorf("unexpected result: %+v", got)
		}
		result <- err
	}
	task := manager.Task{ID: "task", Attempt: 1, WorkerInstance: "instance"}
	raw, _ := json.Marshal(task)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := parent.Call(ctx, workerproto.ChannelTask, "task.assign", raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	req := <-requests
	if req.TaskID != task.ID || req.Attempt != task.Attempt || req.WorkerInstance != task.WorkerInstance || req.Action != "schedule_create" {
		t.Fatalf("wrong bound request: %+v", req)
	}
}

func TestWorkerScheduleToolsRespectScope(t *testing.T) {
	w := newTestWorker()
	var base []agentcore.AgentTool
	for _, tool := range agenttool.ScheduleTools(agenttool.NewSchedule()) {
		base = append(base, &workerScheduleTool{worker: w, template: tool})
	}
	for _, mode := range []string{"read", "write"} {
		tools := attemptTools(base, t.TempDir(), manager.WriteScope{Mode: mode})
		if len(tools) != 3 {
			t.Fatalf("mode %s admitted %d schedule tools", mode, len(tools))
		}
		for _, tool := range tools {
			if _, ok := tool.(*workerScheduleTool); !ok {
				t.Fatalf("mode %s replaced owner-bound scheduler with %T", mode, tool)
			}
		}
	}
}

func TestWorkerBootstrapRespectsScheduleAllowlist(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_SANDBOX", "auto")
	t.Setenv("GOLDER_PERMISSIONS", "auto")
	t.Cleanup(func() { provider.SetProcessProxyURL(nil) })
	w := newTestWorker()
	w.project = t.TempDir()
	w.config = config.FileConfig{NoSkills: true}
	launch := manager.WorkerLaunch{
		Provider: "openai", Model: "local-model", BaseURL: "http://127.0.0.1:9000/v1",
		Permissions: "auto", Sandbox: "auto", AllowedTools: []string{"schedule_create", "schedule_list"},
	}
	raw, _ := json.Marshal(launch)
	if err := w.configure(raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.closeEnvironment)
	found := map[string]bool{}
	for _, tool := range w.tools {
		if _, ok := tool.(*workerScheduleTool); ok {
			found[tool.Name()] = true
		}
	}
	if !found["schedule_create"] || !found["schedule_list"] || found["schedule_delete"] || len(found) != 2 {
		t.Fatalf("scheduler tools ignored owner allowlist: %v", found)
	}
}
