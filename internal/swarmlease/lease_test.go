package swarmlease

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLeaseCrashHelper(t *testing.T) {
	if os.Getenv("GOLDER_TEST_SWARM_OWNER") != "1" {
		t.Skip("subprocess helper")
	}
	lease, err := New(os.Getenv("GOLDER_TEST_SWARM_DIR"))
	if err != nil {
		fmt.Fprintln(os.Stdout, "error:", err)
		os.Exit(2)
	}
	fmt.Fprintln(os.Stdout, lease.Path())
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	// Exit without deferred cleanup, as a crash would. No signal capability or
	// PTY is needed, and the kernel must release the still-held file lock.
	os.Exit(91)
}

func TestWatcherDetectsOwnerProcessCrash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "owners")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLeaseCrashHelper$")
	cmd.Env = append(os.Environ(), "GOLDER_TEST_SWARM_OWNER=1", "GOLDER_TEST_SWARM_DIR="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !waited {
			_ = cmd.Wait()
		}
	})
	path, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	watch, err := Open(strings.TrimSpace(path), dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	if exited, err := watch.OwnerExited(); err != nil || exited {
		t.Fatalf("live owner: exited=%t err=%v", exited, err)
	}
	if _, err := fmt.Fprintln(stdin, "exit"); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waited = true
	deadline := time.Now().Add(3 * time.Second)
	for {
		exited, err := watch.OwnerExited()
		if err != nil {
			t.Fatal(err)
		}
		if exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("process death did not release the exact owner lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWatcherDoesNotFollowAReplacedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow renaming an open locked file")
	}
	dir := filepath.Join(t.TempDir(), "owners")
	lease, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	watch, err := Open(lease.Path(), dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	if err := os.Rename(lease.Path(), lease.Path()+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lease.Path(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if exited, err := watch.OwnerExited(); err != nil || exited {
		t.Fatalf("replacement path changed owner identity: exited=%t err=%v", exited, err)
	}
	lease.Close()
	if exited, err := watch.OwnerExited(); err != nil || !exited {
		t.Fatalf("released original identity not detected: exited=%t err=%v", exited, err)
	}
}

func TestWatchRequiresLiveOwnerAndPrivateIdentity(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("empty owner root fell back to the working directory")
	}
	dir := filepath.Join(t.TempDir(), "owners")
	lease, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := lease.Path()
	lease.Close()
	if w, err := Open(path, dir, true); err == nil {
		w.Close()
		t.Fatal("registration accepted an already released owner")
	}
	if w, err := Open(path, filepath.Join(dir, "other"), false); err == nil {
		w.Close()
		t.Fatal("registration accepted a path outside its private owner directory")
	}
	watch, err := Open(path, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	if exited, err := watch.OwnerExited(); err != nil || !exited {
		t.Fatalf("initial daemon did not detect already-dead parent: %t, %v", exited, err)
	}
}
