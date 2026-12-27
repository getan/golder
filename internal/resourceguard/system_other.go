//go:build !darwin && !linux && !windows

package resourceguard

import (
	"context"
	"errors"
)

func (systemSampler) Processes(context.Context) ([]Process, error) {
	return nil, errors.New("resourceguard: process accounting unsupported on this platform")
}

func (systemSampler) Lookup(context.Context, int) (Process, bool, error) {
	return Process{}, false, errors.New("resourceguard: process accounting unsupported on this platform")
}

func (systemSampler) Resident(context.Context, Identity) (uint64, error) {
	return 0, errors.New("resourceguard: process accounting unsupported on this platform")
}

func systemPressure() (Pressure, bool) { return PressureUnknown, false }
