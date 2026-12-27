//go:build darwin

package execsess

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestDarwinGroupAnchorObservesExitBeforeReaping(t *testing.T) {
	cmd, barrier, err := guardedCommand([]string{"/bin/sh", "-c", "exit 0"})
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.abort()
	configurePipeProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := barrier.parentStarted(); err != nil {
		barrier.abort()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	anchor, err := newDarwinGroupAnchor(cmd)
	if err != nil {
		barrier.abort()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	if err := barrier.release(); err != nil {
		_ = anchor.reap()
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := anchor.waitExit(ctx); err != nil {
		_ = anchor.reap()
		t.Fatal(err)
	}
	if err := anchor.reap(); err != nil {
		t.Fatal(err)
	}
	if err := anchor.signal(true); err == nil {
		t.Fatal("reaped group identity was still signalable")
	}
}

func TestDarwinGroupAnchorOwnedSignalProbe(t *testing.T) {
	if os.Getenv("GOLDER_TEST_OWNED_SIGNALS") != "1" {
		t.Skip("explicit owned-group signal probe not requested")
	}
	cmd, barrier, err := guardedCommand([]string{"/bin/sh", "-c", "IFS= read -r line"})
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.abort()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	configurePipeProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := barrier.parentStarted(); err != nil {
		barrier.abort()
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	anchor, err := newDarwinGroupAnchor(cmd)
	if err != nil {
		barrier.abort()
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	if err := barrier.release(); err != nil {
		_ = stdin.Close()
		_ = anchor.reap()
		t.Fatal(err)
	}
	if err := anchor.signal(false); err != nil {
		_ = stdin.Close()
		_ = anchor.reap()
		t.Fatalf("owned-group signal: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := anchor.waitExit(ctx); err != nil {
		_ = stdin.Close()
		_ = anchor.reap()
		t.Fatal(err)
	}
	if err := anchor.reap(); err == nil {
		t.Fatal("group signal did not terminate the child")
	}
}
