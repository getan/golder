//go:build !darwin && !linux && !windows

package resourceguard

import "errors"

func systemSignalReady() error {
	return errors.New("resourceguard: verified process signaling unsupported")
}

func signalIdentity(Identity, bool) error {
	return systemSignalReady()
}
