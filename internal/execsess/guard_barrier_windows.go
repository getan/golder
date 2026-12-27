//go:build windows

package execsess

import (
	"errors"
	"os/exec"
)

type launchBarrier struct{}

func guardedCommand([]string) (*exec.Cmd, *launchBarrier, error) {
	return nil, nil, errors.New("execsess: guarded launch is unavailable on Windows")
}

func (*launchBarrier) parentStarted() error {
	return errors.New("execsess: guarded launch unavailable")
}
func (*launchBarrier) release() error { return errors.New("execsess: guarded launch unavailable") }
func (*launchBarrier) abort()         {}
