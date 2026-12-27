//go:build darwin

package resourceguard

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestDarwinSignalerFailsClosedWithoutStableProcessHandle(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "IFS= read -r line")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	p, exists, err := NewSystemSampler().Lookup(t.Context(), cmd.Process.Pid)
	if err != nil || !exists {
		t.Fatalf("child lookup: %+v %t %v", p, exists, err)
	}
	if err := (SystemSignaler{}).Signal(context.Background(), p.Identity, true); err == nil {
		t.Fatal("an unstable PID signal was allowed")
	}
	if current, exists, err := NewSystemSampler().Lookup(t.Context(), p.PID); err != nil || !exists || current.Identity != p.Identity {
		t.Fatalf("child was unexpectedly terminated: %+v %t %v", current, exists, err)
	}
}

// This opt-in probe checks only a child owned by this test. It exists for
// environments that need to distinguish sandbox signal restrictions from host
// capabilities; it is not a claim that PID-based signaling is race-free.
func TestDarwinOwnedChildSignalProbe(t *testing.T) {
	if os.Getenv("GOLDER_TEST_OWNED_SIGNALS") != "1" {
		t.Skip("explicit owned-child signal probe not requested")
	}
	cmd := exec.Command("/bin/sh", "-c", "IFS= read -r line")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("owned-child signal-zero probe: %v", err)
	}
}
