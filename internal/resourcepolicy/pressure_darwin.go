//go:build darwin

package resourcepolicy

import "golang.org/x/sys/unix"

func systemPressure() (Pressure, bool) {
	n, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return PressureUnknown, false
	}
	switch n {
	case 1:
		return PressureNormal, true
	case 2:
		return PressureWarning, true
	case 4:
		return PressureCritical, true
	default:
		return PressureUnknown, false
	}
}
