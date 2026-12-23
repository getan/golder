//go:build unix

package agenttool

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestSharedPaneCloseDetachesWithoutQuittingCoowner(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := shortRoot(t)
	runtimeRoot, err := filepath.Abs(filepath.Join("../..", ".bt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(runtimeRoot, 0o700); err != nil {
		t.Skipf("short test runtime is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeRoot) })
	t.Setenv("XDG_RUNTIME_DIR", runtimeRoot)
	if err := ConfigureEmbeddedBrowser(os.Args[0]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigureEmbeddedBrowser("") })
	g := NewControlGuard(root)
	ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: g}}, "session-a")
	spec, err := controlledBrowserSpec(g, root, "browser", "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	opts, err := browserpool.Options(spec.Profile, browserLoginProfile(root, spec.PersistentProfile), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(opts.RuntimeDir); err == nil {
		t.Skip("temporary browser runtime path is already in use")
	} else if !os.IsNotExist(err) {
		t.Skipf("temporary browser runtime cannot be inspected: %v", err)
	}
	if err := os.MkdirAll(opts.RuntimeDir, 0o700); err != nil {
		t.Skipf("temporary browser runtime is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(opts.RuntimeDir) })
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.StateDir, "hub.auth"), []byte("test-master"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", browserhost.SharedSocket(opts.RuntimeDir))
	if err != nil {
		t.Skipf("Unix sockets unavailable: %v", err)
	}
	if err := os.Chmod(browserhost.SharedSocket(opts.RuntimeDir), 0o600); err != nil {
		t.Fatal(err)
	}
	requested := make(chan struct{})
	var once sync.Once
	var paths []string
	var mu sync.Mutex
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		var request struct {
			ID, BrowserID, HubEpoch, OwnerLabel string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.BrowserID != "browser-a" || request.HubEpoch != "hub-a" || request.OwnerLabel != spec.LeaseID {
			http.Error(w, "wrong target", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/request-pane-stop":
			once.Do(func() { close(requested) })
			_, _ = w.Write([]byte(`{"state":"requested"}`))
		case "/inspect":
			_, _ = w.Write([]byte(`{"state":"live","owner":"absent"}`))
		case "/ack-pane-stop":
			_, _ = w.Write([]byte(`{"state":"acknowledged"}`))
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	control := newControlFake(t, spec.Socket, "browser-a", "quit")
	pane := browserPane{Root: root, Name: "browser", Managed: true, Embedded: true, WindowID: "pane-a", Socket: spec.Socket,
		BrowserID: "browser-a", ConversationID: spec.ConversationID, Instance: spec.Instance, Profile: spec.Profile,
		PersistentProfile: spec.PersistentProfile, OwnerID: g.id, HubEpoch: "hub-a", LeaseID: spec.LeaseID, TrustedLaunch: true}
	fake := &paneCloseFake{result: tuiosctl.WaitResult{Matched: true}, onWait: func(ctx context.Context) {
		select {
		case <-requested:
		case <-ctx.Done():
		}
	}}
	out, err := closePane(context.Background(), fake, tuiosctl.Window{WindowID: "pane-a", ForegroundCmd: "golder"}, pane, false, 3*time.Second, g.id)
	if err != nil || out["close_mode"] != "owner-detached" {
		t.Fatalf("co-owned pane close = %+v %v", out, err)
	}
	if quits, _ := control.counts(); quits != 0 {
		t.Fatalf("co-owner view received %d quit requests", quits)
	}
	mu.Lock()
	joined := strings.Join(paths, ",")
	mu.Unlock()
	if !strings.Contains(joined, "/request-pane-stop") || !strings.Contains(joined, "/ack-pane-stop") {
		t.Fatalf("owner protocol was not completed: %s", joined)
	}
}
