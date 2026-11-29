//go:build windows

package computeruse

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// Every refusal used to read "request failed", which hid whether the target had
// moved, the point was unsafe, or the window exposes no Automation element.
func TestWindowsHelperFailureMapping(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   string
		target bool
	}{
		{name: "target moved", stderr: "GOLDER_UIA_UNAVAILABLE\ntarget lost", target: true},
		{name: "legacy reason only", stderr: "target lost", target: true},
		{name: "unsafe point", stderr: "GOLDER_UIA_UNAVAILABLE\nunsafe point", want: "unsafe point"},
		{name: "focus moved", stderr: "GOLDER_UIA_UNAVAILABLE\nfocus changed", want: "focus changed"},
		{name: "no automation action", stderr: "GOLDER_UIA_UNAVAILABLE\naction unavailable", want: "action unavailable"},
		{name: "input partially sent", stderr: "GOLDER_INPUT_PARTIAL", want: "partially dispatched"},
		{name: "capture unavailable", stderr: "GOLDER_CAPTURE_UNAVAILABLE", want: "capture is unavailable"},
		{name: "silent host", stderr: "", want: "without a reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := windowsHelperFailure(tc.stderr)
			if err == nil {
				t.Fatal("kept no error")
			}
			if tc.target != errors.Is(err, ErrTargetLost) {
				t.Fatalf("errors.Is(ErrTargetLost) = %v, want %v (%v)", errors.Is(err, ErrTargetLost), tc.target, err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// The host compiles its C# helper at run time, so nothing but running it proves
// the script and the helper still build. A snapshot of a window that does not
// exist must come back as a lost target, never as a script or compile failure.
func TestWindowsHelperReportsItsRefusal(t *testing.T) {
	backend, err := newWindowsBackend()
	if err != nil {
		t.Skipf("no PowerShell host: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := backend.run(ctx, windowsUIARequest{Op: "snapshot", HWND: 0, PID: 1}); !errors.Is(err, ErrTargetLost) {
		t.Fatalf("refusal = %v, want ErrTargetLost; an Add-Type or script error surfaces here", err)
	}
}

func TestWindowsProtectedExecutables(t *testing.T) {
	for _, path := range []string{`C:\golder.exe`, `C:\Windows\System32\cmd.exe`, `C:\Windows\System32\consent.exe`} {
		if !protectedWindowsExecutable(path) {
			t.Errorf("executable %q should be protected", path)
		}
	}
	if protectedWindowsExecutable(`C:\Apps\Calculator.exe`) {
		t.Fatal("ordinary app should not be protected")
	}
}

func TestWindowsRejectsInvalidActionsBeforeNativeCalls(t *testing.T) {
	b := &windowsBackend{}
	for _, test := range []struct{ action, text string }{
		{"unknown", ""}, {"click", "unexpected"}, {"fill", "bad\x00text"},
	} {
		if err := b.Act(context.Background(), Target{}, "", "", test.action, test.text); !errors.Is(err, ErrNotAllowed) {
			t.Fatalf("action %q text %q: %v", test.action, test.text, err)
		}
	}
}

func TestWindowsHelperOutputIsBounded(t *testing.T) {
	var output boundedWindowsOutput
	if _, err := output.Write([]byte(strings.Repeat("x", 12<<20))); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Write([]byte("x")); err == nil {
		t.Fatal("oversized output was accepted")
	}
	var diagnostic boundedWindowsDiagnostic
	if n, err := diagnostic.Write([]byte(strings.Repeat("x", 8192))); err != nil || n != 8192 || diagnostic.buffer.Len() != 4096 {
		t.Fatalf("unbounded diagnostic: bytes=%d error=%v stored=%d", n, err, diagnostic.buffer.Len())
	}
}

func TestWindowsRejectsInvalidFrameActions(t *testing.T) {
	b := &windowsBackend{}
	ctx := context.Background()
	if err := b.ClickFrame(ctx, Target{}, "", math.NaN(), 0); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("NaN click: %v", err)
	}
	if err := b.ScrollFrame(ctx, Target{}, "", 0, 0, 0, 6); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("oversized scroll: %v", err)
	}
	if err := b.PressFrame(ctx, Target{}, "", "control"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("modifier key: %v", err)
	}
}
