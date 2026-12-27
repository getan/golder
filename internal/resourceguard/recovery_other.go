//go:build !darwin && !linux

package resourceguard

import (
	"errors"
	"os"
)

func recoveryFileIdentity(os.FileInfo) (string, error) {
	return "", errors.New("resourceguard: recovery unsupported on this platform")
}
