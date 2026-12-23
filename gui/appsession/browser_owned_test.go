package appsession

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserpool"
)

type fakeGUIBrowserLease struct {
	releases atomic.Int32
	stops    atomic.Int32
}

func (f *fakeGUIBrowserLease) Release(context.Context) browserpool.ReleaseResult {
	f.releases.Add(1)
	return browserpool.ReleaseResult{State: browserpool.ReleaseDetached}
}
func (*fakeGUIBrowserLease) Observe(context.Context) (string, error) { return "live", nil }
func (f *fakeGUIBrowserLease) StopHeartbeat()                        { f.stops.Add(1) }

func installFakeOwnedBrowser(t *testing.T, project, conversation, owner string, lease *fakeGUIBrowserLease) {
	t.Helper()
	project, err := filepath.Abs(project)
	if err != nil {
		t.Fatal(err)
	}
	scope := browserOwnerScope{project: filepath.Clean(project), conversation: conversation, owner: owner}
	key := ownedBrowserKey{socket: project + "/socket", browserID: "browser", leaseID: owner}
	ownedBrowsers.Lock()
	if ownedBrowsers.scopes[scope] == nil {
		ownedBrowsers.scopes[scope] = make(map[ownedBrowserKey]*ownedBrowser)
	}
	ownedBrowsers.scopes[scope][key] = &ownedBrowser{lease: lease, project: project, owner: owner, cancel: func() {}, unregister: func() {}}
	ownedBrowsers.Unlock()
	t.Cleanup(func() {
		ownedBrowsers.Lock()
		delete(ownedBrowsers.scopes, scope)
		ownedBrowsers.Unlock()
	})
}

func TestOwnedBrowserCleanupIsBoundToGuardAndConversation(t *testing.T) {
	project := t.TempDir()
	a, b, other := &fakeGUIBrowserLease{}, &fakeGUIBrowserLease{}, &fakeGUIBrowserLease{}
	installFakeOwnedBrowser(t, project, "session-a", "guard-a", a)
	installFakeOwnedBrowser(t, project, "session-a", "guard-b", b)
	installFakeOwnedBrowser(t, project, "session-b", "guard-a", other)
	results := ReleaseOwnedBrowserSession(context.Background(), project, "session-a", "guard-a")
	if len(results) != 1 || results[0].State != browserpool.ReleaseDetached || a.releases.Load() != 1 || a.stops.Load() != 1 {
		t.Fatalf("owner release = %+v", results)
	}
	if b.releases.Load() != 0 || other.releases.Load() != 0 {
		t.Fatal("cleanup crossed a guard or conversation boundary")
	}
	if got := ReleaseOwnedBrowserSession(context.Background(), project, "session-a", "guard-a"); len(got) != 0 {
		t.Fatalf("repeated release = %+v", got)
	}
}

func TestSessionHubSwitchKeepsBackgroundBrowserOwner(t *testing.T) {
	hub, first, _, project := setupConcurrentHub(t)
	guard := agenttool.NewControlGuard(project)
	tool := &agenttool.BrowserTool{Control: guard}
	first.mu.Lock()
	first.opt.Tools = append(first.opt.Tools, tool)
	first.mu.Unlock()
	owner := agenttool.BrowserOwnerIDs([]agentcore.AgentTool{tool})[0]
	lease := &fakeGUIBrowserLease{}
	installFakeOwnedBrowser(t, project, first.SessionID(), owner, lease)
	second, err := hub.NewSession(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	if lease.releases.Load() != 0 || lease.stops.Load() != 0 {
		t.Fatal("switching to a new foreground closed the background browser")
	}
	if _, err := hub.Resume(context.Background(), first.SessionID()); err != nil {
		t.Fatal(err)
	}
	if lease.releases.Load() != 0 || hub.Current() == second {
		t.Fatal("resuming a background session released its browser")
	}
	if err := hub.Close(); err != nil {
		t.Fatal(err)
	}
	if lease.releases.Load() != 1 {
		t.Fatalf("closing the session released %d times", lease.releases.Load())
	}
}
