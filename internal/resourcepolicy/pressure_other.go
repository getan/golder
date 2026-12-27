//go:build !darwin && !linux

package resourcepolicy

func systemPressure() (Pressure, bool) { return PressureUnknown, false }
