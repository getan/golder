//go:build darwin

package resourceguard

import (
	"errors"
)

func systemSignalReady() error {
	return errors.New("resourceguard: stable process signaling unavailable on Darwin")
}

func signalIdentity(Identity, bool) error { return systemSignalReady() }
