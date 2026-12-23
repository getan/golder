package agenttool

import (
	"context"
	"errors"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

func TestNativeBrowserStartupCancellationRollsBackExactOwner(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := shortRoot(t)
	guard := NewControlGuard(root)
	guard.Mode.Set(permissions.FullAccess)
	ConfigureBrowserSession([]agentcore.AgentTool{&BrowserTool{Control: guard}}, "session-a")
	ctx, cancel := context.WithCancel(context.Background())
	ctx = withControlGuard(ctx, guard)
	var launched, aborted NativeBrowserRequest
	ConfigureNativeBrowserLauncher(func(_ context.Context, req NativeBrowserRequest) error {
		launched = req
		cancel()
		return nil
	})
	ConfigureNativeBrowserAborter(func(cleanup context.Context, req NativeBrowserRequest) error {
		if cleanup.Err() != nil {
			t.Fatal("cleanup inherited the canceled tool context")
		}
		aborted = req
		return nil
	})
	t.Cleanup(func() {
		ConfigureNativeBrowserLauncher(nil)
		ConfigureNativeBrowserAborter(nil)
	})
	_, err := startNativeBrowserWithProfile(ctx, root, "browser", "about:blank", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("startup error = %v", err)
	}
	if launched.ConversationID != "session-a" || launched.OwnerID != guard.id || launched.LeaseID == "" || aborted != launched {
		t.Fatalf("rollback target differs from launch: launched=%+v aborted=%+v", launched, aborted)
	}
}
