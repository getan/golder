//go:build !unix && !windows

package swarmlease

import (
	"errors"
	"os"
)

func tryLock(*os.File) (bool, error) {
	return false, errors.New("swarm owner leases are unavailable on this platform")
}

func unlock(*os.File) error { return nil }
