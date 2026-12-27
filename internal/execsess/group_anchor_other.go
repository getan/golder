//go:build !darwin && !linux

package execsess

import (
	"errors"
	"os/exec"
)

func newLaunchGroupAnchor(*exec.Cmd) (launchGroupAnchor, error) {
	return nil, errors.New("execsess: pinned process-group anchor unavailable on this platform")
}
