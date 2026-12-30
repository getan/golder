package workspacebackend

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/tuiosctl"
	"github.com/getan/golder/internal/workerproto"
)

func pipeWorkerPeer(t *testing.T, handler workerproto.Handler) *workerproto.Peer {
	t.Helper()
	client, server := net.Pipe()
	serverSession, err := workerproto.NewServerSessionWithToken(server, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	serverPeer := workerproto.NewPeer(serverSession, handler)
	go serverPeer.Serve()
	clientSession, err := workerproto.NewClientSessionWithToken(client, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	clientPeer := workerproto.NewPeer(clientSession, nil)
	go clientPeer.Serve()
	t.Cleanup(func() { _ = clientPeer.Close(); _ = serverPeer.Close() })
	return clientPeer
}

func TestBootstrapUsesVerifiedPaneAndDoesNotPersistCredentials(t *testing.T) {
	var mu sync.Mutex
	configured := false
	var received manager.WorkerLaunch
	handler := workerproto.HandlerFunc(func(_ context.Context, _ workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "worker.hello":
			ready := configured
			return json.Marshal(manager.WorkerHello{PID: 123, PaneID: "pane-one", Project: "/project",
				Provider: "dashscope", Model: "qwen-plus", ProviderReady: &ready})
		case "worker.configure":
			if err := json.Unmarshal(raw, &received); err != nil {
				return nil, err
			}
			configured = true
			return json.RawMessage(`{"configured":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
	})
	backend := NewWorkspaceBackend("test")
	peer := pipeWorkerPeer(t, handler)
	backend.peers["socket"] = peer
	t.Cleanup(func() { _ = backend.Close() })
	worker := manager.Worker{GWPSocket: "socket", GWPTokenFile: "token-file"}
	status := workspaceStatus{Running: true, Instance: "workspace-instance", Panes: json.RawMessage(`{"windows":[{"window_id":"pane-one"}]}`)}
	launch := &manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", APIKey: "owner-secret", Permissions: "auto", Sandbox: "auto"}
	got, err := backend.bindWorker(t.Context(), worker, status, launch)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !configured || received.APIKey != "owner-secret" || got.PaneID != "pane-one" || !got.Dispatchable() {
		t.Fatalf("bootstrap did not configure the expected worker: %+v", got)
	}
	data, _ := json.Marshal(got)
	if strings.Contains(string(data), "owner-secret") || strings.Contains(fmt.Sprintf("%+v", launch), "owner-secret") {
		t.Fatal("credential escaped into worker metadata or formatted launch")
	}
}

func TestWorkerArgumentsNeverContainProviderCredentials(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	req := manager.CreateWorkerRequest{Project: "/project", Provider: "dashscope", Model: "qwen-plus",
		Capabilities: []string{"read"}, Launch: &manager.WorkerLaunch{APIKey: "key-secret", ProxyURL: "http://user:proxy-secret@proxy.invalid"}}
	args := strings.Join(workerAgentArgs(req, "socket", "token-file"), " ")
	if strings.Contains(args, "key-secret") || strings.Contains(args, "proxy-secret") || strings.Contains(args, "--provider") || strings.Contains(args, "--model") {
		t.Fatalf("sensitive or stale launch data appeared in argv: %s", args)
	}
	if !strings.Contains(args, "--home") || !strings.Contains(args, "--project") {
		t.Fatalf("missing worker routing arguments: %s", args)
	}
}

type recordingPaneRenamer struct {
	window, name string
	result       tuiosctl.RenameResult
	err          error
}

func (r *recordingPaneRenamer) RenameWindow(_ context.Context, window, name string) (tuiosctl.RenameResult, error) {
	r.window, r.name = window, name
	return r.result, r.err
}

func TestWorkerPaneUsesLogicalName(t *testing.T) {
	command := []string{"golder", "swarm-worker", "--project", "/project"}
	params, err := workerPaneParams("auth-reviewer", "/project", command)
	if err != nil {
		t.Fatal(err)
	}
	if params.Name != "auth-reviewer" || params.Cwd != "/project" || params.Focus || !params.CloseOnExit || len(params.Command) != len(command) {
		t.Fatalf("worker pane parameters = %+v", params)
	}
	if _, err := workerPaneParams("bad/name", "/project", command); err == nil {
		t.Fatal("invalid worker name was accepted for a pane")
	}
}

func TestBootstrapPaneRenameUsesVerifiedWorkerIdentity(t *testing.T) {
	worker := manager.Worker{Name: "auth-reviewer", PaneID: "full-pane-id"}
	renamer := &recordingPaneRenamer{result: tuiosctl.RenameResult{WindowID: worker.PaneID, DisplayName: worker.Name}}
	if err := renameWorkerPane(t.Context(), renamer, worker); err != nil {
		t.Fatal(err)
	}
	if renamer.window != worker.PaneID || renamer.name != worker.Name {
		t.Fatalf("renamed %q to %q, want exact worker pane and name", renamer.window, renamer.name)
	}
	renamer.result.WindowID = "other-pane"
	if err := renameWorkerPane(t.Context(), renamer, worker); err == nil {
		t.Fatal("accepted a rename response for another pane")
	}
	renamer.result = tuiosctl.RenameResult{WindowID: worker.PaneID, DisplayName: "swarm-worker"}
	if err := renameWorkerPane(t.Context(), renamer, worker); err == nil {
		t.Fatal("accepted a rename response with the wrong display name")
	}
	renamer.window = ""
	worker.PaneID = ""
	if err := renameWorkerPane(t.Context(), renamer, worker); err == nil || renamer.window != "" {
		t.Fatal("attempted a rename without a verified pane")
	}
}

func TestReleaseStoppedWorkerDropsLaunchStateAndEndpointFiles(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "worker.token")
	if err := os.WriteFile(token, []byte("worker-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := NewWorkspaceBackend("test")
	backend.launches["worker"] = &manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus"}
	backend.releaseStoppedWorker(manager.Worker{ID: "worker", GWPSocket: filepath.Join(dir, "worker.sock"), GWPTokenFile: token})
	backend.mu.Lock()
	_, launchKept := backend.launches["worker"]
	backend.mu.Unlock()
	if launchKept {
		t.Fatal("stopped worker launch state was retained")
	}
	if _, err := os.Stat(token); !os.IsNotExist(err) {
		t.Fatalf("stopped worker endpoint token was retained: %v", err)
	}
}

func TestAssignmentRefreshesCredentialBeforeSendingTask(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var credential string
	handler := workerproto.HandlerFunc(func(_ context.Context, _ workerproto.Channel, method string, raw json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		methods = append(methods, method)
		if method == "worker.credential" {
			var request struct {
				APIKey string `json:"apiKey"`
			}
			if err := json.Unmarshal(raw, &request); err != nil {
				return nil, err
			}
			credential = request.APIKey
		}
		return json.RawMessage(`{}`), nil
	})
	backend := NewWorkspaceBackend("test")
	backend.peers["worker"] = pipeWorkerPeer(t, handler)
	backend.launches["worker"] = &manager.WorkerLaunch{Provider: "dashscope", ResolveAPIKey: func(context.Context) string { return "refreshed-secret" }}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.Send(t.Context(), manager.Worker{ID: "worker"}, "task.assign", json.RawMessage(`{"id":"task"}`)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != "worker.credential" || methods[1] != "task.assign" || credential != "refreshed-secret" {
		t.Fatalf("unexpected control sequence: %v", methods)
	}
}

func TestOwnerControlReturnsLivePermissionsForBoundWorker(t *testing.T) {
	backend := NewWorkspaceBackend("test")
	t.Cleanup(func() { _ = backend.Close() })
	mode := permissions.New(permissions.Auto)
	backend.launches["worker"] = &manager.WorkerLaunch{Permissions: "auto", ResolvePermissions: func() string { return mode.Mode().String() }}
	worker := manager.Worker{ID: "worker", WorkerInstance: "instance-one"}
	raw, _ := json.Marshal(manager.Subscription{TaskID: "task", Attempt: 1, WorkerInstance: worker.WorkerInstance})
	for _, want := range []string{"auto", "ask"} {
		if want == "ask" {
			mode.Set(permissions.Ask)
		}
		result, err := backend.handleOwnerControl(t.Context(), worker, workerproto.ChannelControl, "owner.permissions", raw)
		if err != nil || !strings.Contains(string(result), `"`+want+`"`) {
			t.Fatalf("live owner mode = %s, %v; want %s", result, err, want)
		}
	}
	wrong, _ := json.Marshal(manager.Subscription{TaskID: "task", Attempt: 1, WorkerInstance: "other"})
	if _, err := backend.handleOwnerControl(t.Context(), worker, workerproto.ChannelControl, "owner.permissions", wrong); err == nil {
		t.Fatal("owner policy was supplied for another worker instance")
	}
}
