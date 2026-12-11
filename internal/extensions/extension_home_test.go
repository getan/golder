package extensions

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestExtensionHomeLeavesRoomForNestedSockets pins why an extension HOME is
// created under /tmp rather than os.TempDir(). On macOS os.TempDir() is
// /var/folders/<...>/T, and a daemon socket under
// $HOME/.local/state/<program>/ exceeds sun_path's 104-byte limit there.
func TestExtensionHomeLeavesRoomForNestedSockets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket paths do not apply on Windows")
	}
	if info, err := os.Stat("/tmp"); err != nil || !info.IsDir() {
		t.Skip("/tmp is not available to this test process")
	}
	home, err := newExtensionHome()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(home) }()

	socket := filepath.Join(home, ".local", "state", "example-daemon", "daemon.sock")
	if len(socket) >= 104 {
		t.Fatalf("socket path is %d bytes, over macOS sun_path's 103-byte limit: %s", len(socket), socket)
	}
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on nested socket %s: %v", socket, err)
	}
	_ = listener.Close()
}

// TestPrepareCommandGivesExtensionsRoomForNestedSockets pins the fix at the
// real launch entry point: the throwaway HOME that prepareCommand hands to an
// extension (and exports as HOME/TMPDIR/XDG_STATE_HOME) must be short enough
// for a daemon socket under it, which the old os.MkdirTemp("", ...) was not.
func TestPrepareCommandGivesExtensionsRoomForNestedSockets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket paths do not apply on Windows")
	}
	program := filepath.Join(t.TempDir(), executableName("probe"))
	if err := os.WriteFile(program, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd, cleanup, err := prepareCommand(context.Background(), SourceConfig{Command: program}, t.TempDir(), []string{program}, io.Discard)
	if err != nil {
		t.Skipf("extension sandbox unavailable in this environment: %v", err)
	}
	defer cleanup()

	var home string
	for _, pair := range cmd.Env {
		if len(pair) > 5 && pair[:5] == "HOME=" {
			home = pair[5:]
		}
	}
	if home == "" {
		t.Fatal("extension environment has no HOME")
	}
	socket := filepath.Join(home, ".local", "state", "example-daemon", "daemon.sock")
	if len(socket) >= 104 {
		t.Fatalf("socket path is %d bytes, over macOS sun_path's 103-byte limit: %s", len(socket), socket)
	}
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on nested socket %s: %v", socket, err)
	}
	_ = listener.Close()
}
