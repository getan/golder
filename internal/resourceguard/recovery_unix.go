//go:build darwin || linux

package resourceguard

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func recoveryFileIdentity(info os.FileInfo) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("resourceguard: cleanup marker identity unavailable")
	}
	return fmt.Sprintf("%d:%d:%d:%d:", stat.Dev, stat.Ino, info.Size(), info.ModTime().UnixNano()), nil
}
