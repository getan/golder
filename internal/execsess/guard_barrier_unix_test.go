//go:build !windows

package execsess

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGuardBarrierDoesNotRunUntilReleased(t *testing.T) {
	file := filepath.Join(t.TempDir(), "started")
	cmd, barrier, err := guardedCommand([]string{"/bin/sh", "-c", `printf started > "$1"`, "test", file})
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.abort()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := barrier.parentStarted(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("command ran before release: %v", err)
	}
	if err := barrier.release(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(file); err != nil || string(content) != "started" {
		t.Fatalf("released command output = %q, %v", content, err)
	}
	if err := barrier.release(); err == nil {
		t.Fatal("barrier was released twice")
	}
}

func TestGuardBarrierAbortNeverRunsCommand(t *testing.T) {
	file := filepath.Join(t.TempDir(), "started")
	cmd, barrier, err := guardedCommand([]string{"/bin/sh", "-c", `printf started > "$1"`, "test", file})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		barrier.abort()
		t.Fatal(err)
	}
	if err := barrier.parentStarted(); err != nil {
		barrier.abort()
		t.Fatal(err)
	}
	barrier.abort()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("aborted barrier exited successfully")
		}
	case <-time.After(time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("aborted barrier did not exit")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("command ran after abort: %v", err)
	}
}
