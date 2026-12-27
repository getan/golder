//go:build darwin || linux

package resourceguard

import (
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPeerIdentityBindsKernelSocketPeer(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := os.NewFile(uintptr(fds[0]), "peer-a")
	b := os.NewFile(uintptr(fds[1]), "peer-b")
	defer a.Close()
	defer b.Close()
	conn, err := net.FileConn(a)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	id, err := PeerIdentity(t.Context(), conn, NewSystemSampler())
	if err != nil || id.PID != os.Getpid() || id.Start == 0 {
		t.Fatalf("peer = %+v, %v", id, err)
	}
}
