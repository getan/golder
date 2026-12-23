package managerworker

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/workerproto"
)

func TestBootstrapUsesOwnerRouteNotDaemonCredentials(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_SANDBOX", "auto")
	t.Setenv("GOLDER_PERMISSIONS", "auto")
	t.Setenv("GOLDER_PROXY", "http://daemon-proxy.invalid:9999")
	t.Setenv("DASHSCOPE_API_KEY", "daemon-secret")
	t.Cleanup(func() { provider.SetProcessProxyURL(nil) })
	w := newTestWorker()
	w.project = t.TempDir()
	w.config = config.FileConfig{NoSkills: true}
	w.providerReady, w.providerIssue = false, "awaiting session bootstrap"
	launch := manager.WorkerLaunch{
		Provider: "dashscope", Model: "qwen-plus", APIKey: "owner-secret",
		BaseURL: "https://owner.invalid/v1", ProxyURL: "http://owner-proxy.invalid:7897",
		AllowedTools: []string{"read", "grep"}, Permissions: "ask", Sandbox: "auto",
	}
	raw, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.configure", raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.closeEnvironment)
	if !w.providerReady || w.env.ProviderName != "dashscope" || w.model != "qwen-plus" {
		t.Fatalf("wrong worker identity: provider=%s model=%s ready=%t", w.env.ProviderName, w.model, w.providerReady)
	}
	if got := w.env.Credentials.GetAPIKey(context.Background(), "dashscope"); got != "owner-secret" {
		t.Fatal("worker did not receive the selected credential")
	}
	if got := w.env.Credentials.GetAPIKey(context.Background(), "other"); got != "" {
		t.Fatal("worker inherited an unrelated ambient credential")
	}
	if got := provider.ProxyURL(); got != launch.ProxyURL {
		t.Fatalf("worker proxy route = %q", got)
	}
	if got := len(w.tools); got == 0 {
		t.Fatal("worker has no admitted tools")
	}
	for _, tool := range w.tools {
		if tool.Name() == "bash" || tool.Name() == "apply_patch" {
			t.Fatalf("bootstrap widened tool policy: %s", tool.Name())
		}
	}
	if _, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.configure", raw); err == nil {
		t.Fatal("bootstrap was accepted twice")
	}
	update := json.RawMessage(`{"provider":"dashscope","apiKey":"refreshed-owner-secret"}`)
	if _, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.credential", update); err != nil {
		t.Fatal(err)
	}
	if got := w.env.Credentials.GetAPIKey(t.Context(), "dashscope"); got != "refreshed-owner-secret" {
		t.Fatal("credential refresh did not update the selected provider")
	}
	if _, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.credential", json.RawMessage(`{"provider":"openai","apiKey":"unrelated"}`)); err == nil {
		t.Fatal("credential refresh switched provider identity")
	}
	w.running = true
	if _, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.credential", update); err == nil {
		t.Fatal("credential refresh was accepted during a task")
	}
	w.running = false
}

func TestBootstrapRejectsArbitraryEnvironmentAndDoesNotPrintSecrets(t *testing.T) {
	w := newTestWorker()
	w.providerReady = false
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", APIKey: "owner-secret",
		ProviderEnv: map[string]string{"LD_PRELOAD": "private-value"}, Permissions: "auto", Sandbox: "auto"}
	raw, _ := json.Marshal(launch)
	_, err := w.handle(t.Context(), workerproto.ChannelControl, "worker.configure", raw)
	if err == nil || strings.Contains(err.Error(), "owner-secret") || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("unsafe bootstrap error: %v", err)
	}
	if w.configured || w.providerReady {
		t.Fatal("invalid bootstrap changed worker state")
	}
}

func TestBootstrapAllowsKeylessLocalInference(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_SANDBOX", "auto")
	t.Setenv("GOLDER_PERMISSIONS", "auto")
	t.Cleanup(func() { provider.SetProcessProxyURL(nil) })
	w := newTestWorker()
	w.project, w.providerReady = t.TempDir(), false
	w.config = config.FileConfig{NoSkills: true}
	launch := manager.WorkerLaunch{Provider: "openai", Model: "local-model", BaseURL: "http://127.0.0.1:9000/v1", Permissions: "auto", Sandbox: "auto"}
	raw, _ := json.Marshal(launch)
	if err := w.configure(raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.closeEnvironment)
	if !w.providerReady {
		t.Fatal("keyless local endpoint was reported unready")
	}
	if err := w.updateCredential(json.RawMessage(`{"provider":"openai","apiKey":""}`)); err != nil || !w.providerReady {
		t.Fatalf("empty credential incorrectly blocked local endpoint: %v", err)
	}
}

func TestInheritedProviderSecretsAreRemovedWithoutChangingOtherEnvironment(t *testing.T) {
	env := map[string]string{"DASHSCOPE_API_KEY": "stale", "OPENAI_API_KEY": "other-stale",
		"GOLDER_PROXY": "proxy-secret", "GOLDER_SANDBOX_READABLE": "/stale/root",
		"GOLDER_PERMISSIONS": "full-access", "APP_SETTING": "keep"}
	if err := scrubProviderSecrets(func(name string) error { delete(env, name); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(env) != 1 || env["APP_SETTING"] != "keep" {
		t.Fatalf("unexpected inherited environment: %v", env)
	}
}

func TestBootstrapOverAuthenticatedControlChannel(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_SANDBOX", "auto")
	t.Setenv("GOLDER_PERMISSIONS", "auto")
	t.Cleanup(func() { provider.SetProcessProxyURL(nil) })
	w := newTestWorker()
	w.project, w.token, w.providerReady = t.TempDir(), "test-control-token", false
	w.config = config.FileConfig{NoSkills: true}
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() { w.serveConn(serverConn); close(done) }()
	session, err := workerproto.NewClientSessionWithToken(clientConn, w.token)
	if err != nil {
		t.Fatal(err)
	}
	peer := workerproto.NewPeer(session, nil)
	defer func() {
		_ = peer.Close()
		<-done
		w.closeEnvironment()
	}()
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", APIKey: "control-test-secret",
		Permissions: "auto", Sandbox: "auto", AllowedTools: []string{"read"}}
	raw, _ := json.Marshal(launch)
	if err := peer.Call(t.Context(), workerproto.ChannelTask, "worker.configure", raw, nil); err == nil {
		t.Fatal("bootstrap accepted on the task channel")
	}
	if err := peer.Call(t.Context(), workerproto.ChannelControl, "worker.configure", raw, nil); err != nil {
		t.Fatal(err)
	}
	var hello manager.WorkerHello
	if err := peer.Call(t.Context(), workerproto.ChannelControl, "worker.hello", nil, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Provider != "dashscope" || hello.Model != "qwen-plus" || hello.ProviderReady == nil || !*hello.ProviderReady {
		t.Fatalf("hello does not report the configured provider: %+v", hello)
	}
}

func TestProgressPreviewExcludesThinkingAndRedactsKnownSecrets(t *testing.T) {
	installRedactor(t, "fixture-secret-value")
	w := newTestWorker()
	task := manager.Task{ID: "t", Attempt: 1, WorkerInstance: "i"}
	w.reportEvent(t.Context(), task, "run", assistantEnd(
		agentcore.NewThinkingContent("private reasoning"),
		agentcore.NewTextContent("answer fixture-secret-value"),
	))
	if len(w.events) != 1 {
		t.Fatalf("events = %+v", w.events)
	}
	text := string(w.events[0].Params)
	if strings.Contains(text, "private reasoning") || strings.Contains(text, "fixture-secret-value") || !strings.Contains(text, "answer") {
		t.Fatalf("unsafe progress preview: %s", text)
	}
}
