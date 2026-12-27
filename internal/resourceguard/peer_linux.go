//go:build linux

package resourceguard

import (
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func socketPeerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var credential *unix.Ucred
	var socketErr error
	if err := raw.Control(func(fd uintptr) {
		credential, socketErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if socketErr != nil || credential == nil || credential.Uid != uint32(os.Geteuid()) {
		return 0, errors.New("resourceguard: peer credentials unavailable")
	}
	return int(credential.Pid), nil
}
