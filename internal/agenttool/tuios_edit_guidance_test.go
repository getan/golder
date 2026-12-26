package agenttool

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestTuiosDescriptionGuidesReviewedLocalAndRemoteEdits(t *testing.T) {
	tool := NewTuiosTool(t.TempDir(), true)
	description := tool.Description()
	for _, want := range []string{
		"user-requested file changes",
		"local or SSH/mosh",
		"apply_patch",
		"host_control:true",
		"session",
		"reviewed commands",
		"run with script",
		"does not authorize",
		"Unknown execution state must never be automatically retried",
	} {
		if !strings.Contains(description, want) {
			t.Errorf("tuios guidance missing %q: %s", want, description)
		}
	}
	if got := NewTuiosTool(t.TempDir(), false).Description(); strings.Contains(got, "user-requested file changes") {
		t.Fatalf("read-only tool advertised pane mutations: %s", got)
	}
}

func TestApplyPatchDescriptionDoesNotBanAuthorizedPaneEdits(t *testing.T) {
	description := (&ApplyPatchTool{}).Description()
	for _, want := range []string{"ordinary workspace edits", "authorized terminal-pane"} {
		if !strings.Contains(description, want) {
			t.Errorf("apply_patch guidance missing %q: %s", want, description)
		}
	}
}

func TestPaneFileEditUsesTheAppropriateExecutionMode(t *testing.T) {
	command := "printf '%s\\n' value > report.txt"
	for _, tc := range []struct {
		name       string
		args       tuiosArgs
		wantScript bool
		wantRemote bool
		wantError  bool
	}{
		{"local command", tuiosArgs{Action: "run", Command: command}, false, false, false},
		{"local script", tuiosArgs{Action: "run", Script: command}, true, false, false},
		{"SSH inferred", tuiosArgs{Action: "run", Command: command, RemoteHint: true}, true, true, false},
		{"SSH explicit script", tuiosArgs{Action: "run", Script: command, Remote: true}, true, true, false},
		{"SSH unsafe command mode", tuiosArgs{Action: "run", Command: command, Mode: "command", RemoteHint: true}, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := normalizeRun(&tc.args)
			if (err != nil) != tc.wantError {
				t.Fatalf("normalizeRun error=%v, want error=%t", err, tc.wantError)
			}
			if err == nil && ((tc.args.Script != "") != tc.wantScript || tc.args.Remote != tc.wantRemote) {
				t.Fatalf("normalized arguments = %+v", tc.args)
			}
		})
	}
}

func TestUserOwnedLocalAndSSHPanesStillRequireControl(t *testing.T) {
	t.Setenv("GOLDER_SANDBOX", "auto")
	for _, win := range []tuiosctl.Window{
		{WindowID: "user-local", DisplayName: "local shell", ForegroundCmd: "zsh"},
		{WindowID: "user-ssh", DisplayName: "server", ForegroundCmd: "ssh root@server", CwdHost: "server"},
	} {
		t.Run(win.WindowID, func(t *testing.T) {
			guard := NewControlGuard(t.TempDir())
			if err := guard.checkPaneAt(context.Background(), win, "agent-pane", "session", "socket", true, true); err == nil {
				t.Fatal("user-owned pane allowed input without a host-control grant")
			}
			ctx := agentcore.WithNetworkGrant(agentcore.WithHostControlGrant(context.Background()))
			if err := guard.checkPaneAt(ctx, win, "agent-pane", "session", "socket", true, true); err != nil {
				t.Fatalf("reviewed one-call control should permit pane input: %v", err)
			}
			if err := guard.checkPaneAt(agentcore.WithSandboxRequest(ctx), win, "agent-pane", "session", "socket", true, true); err == nil {
				t.Fatal("user-owned pane bypassed a required sandbox")
			}
		})
	}
}
