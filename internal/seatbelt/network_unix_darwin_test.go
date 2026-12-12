//go:build darwin

package seatbelt

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCallProfileKeepsUnixSocketsWhenNetworkIsOff is the regression for an
// extension that talks to its own daemon over a socket under its HOME: the
// profile used to deny network* outright, which also denied AF_UNIX, so every
// call failed with EPERM and the extension reported "no running daemon".
//
// The socket stays open because the file rules already bound it; IP egress does
// not, and must still be denied in the same profile.
func TestCallProfileKeepsUnixSocketsWhenNetworkIsOff(t *testing.T) {
	runner := &SeatbeltRunner{ProjectDir: t.TempDir(), TmpDir: t.TempDir()}
	path, err := runner.writeCallProfile(CallPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(path) }()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	profile := string(data)

	if !strings.Contains(profile, "(allow network-outbound network-bind)") {
		t.Errorf("the profile denies Unix sockets along with IP:\n%s", profile)
	}
	for _, rule := range []string{
		`(deny network-outbound (remote ip "*:*"))`,
		`(deny network-bind (local ip "*:*"))`,
	} {
		if !strings.Contains(profile, rule) {
			t.Errorf("the profile lost the IP denial %s:\n%s", rule, profile)
		}
	}
	if strings.Contains(profile, "(allow network*)") {
		t.Errorf("network=false still granted full network access:\n%s", profile)
	}
}

// TestCallProfileGrantsEverythingWhenNetworkIsOn keeps the granted case simple:
// one rule, no per-family carve-outs.
func TestCallProfileGrantsEverythingWhenNetworkIsOn(t *testing.T) {
	runner := &SeatbeltRunner{ProjectDir: t.TempDir(), TmpDir: t.TempDir()}
	path, err := runner.writeCallProfile(CallPolicy{Network: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(path) }()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "(allow network*)") {
		t.Errorf("a granted call did not get full network access:\n%s", data)
	}
}

// TestSeatbeltReachesUnixSocketWithNetworkOff proves the profile change in a
// real sandbox, not just in the text: a process confined with network off can
// still connect to a Unix socket, which is how an extension reaches its own
// daemon. The same profile must keep refusing IP.
func TestSeatbeltReachesUnixSocketWithNetworkOff(t *testing.T) {
	requireSandboxExec(t)
	project := t.TempDir()
	// The socket sits in a directory the policy grants, the way an extension's
	// daemon socket sits under its own HOME. It must live somewhere short:
	// t.TempDir() on macOS is /var/folders/<...>/TestName<rand>/NNN, and a
	// socket path is capped at 103 bytes, the same limit this change is about.
	sockDir, err := os.MkdirTemp("/tmp", "sbx-*")
	if err != nil {
		t.Skipf("/tmp is not available to this test: %v", err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sock := filepath.Join(sockDir, "daemon.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	answered := make(chan struct{})
	go func() {
		defer close(answered)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("OK\n"))
	}()

	r := &SeatbeltRunner{ProjectDir: project, TmpDir: t.TempDir()}
	out, err := runSandboxedWithPolicy(t, r, project,
		fmt.Sprintf("printf 'hi\\n' | /usr/bin/nc -w 2 -U %s", sock),
		CallPolicy{WriteDirs: []string{sockDir}})
	if err != nil {
		t.Fatalf("Unix socket unreachable inside the sandbox: %v\n%s", err, out)
	}
	if !strings.Contains(out, "OK") {
		t.Fatalf("the socket did not answer inside the sandbox:\n%s", out)
	}
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener never saw the sandboxed connection")
	}

	// The same profile, same process family: IP egress is still refused.
	tcp, tcpErr := runSandboxed(t, r, project,
		"printf 'GET / HTTP/1.0\\r\\n\\r\\n' | /usr/bin/nc -w 2 1.1.1.1 80")
	if tcpErr == nil {
		t.Fatalf("IP egress was allowed with network off:\n%s", tcp)
	}
}
