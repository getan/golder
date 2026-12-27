//go:build linux

package resourcepolicy

import (
	"math"
	"os"
	"strconv"
	"strings"
)

func systemPressure() (Pressure, bool) {
	data, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return PressureUnknown, false
	}
	return parseLinuxPressure(string(data))
}

func parseLinuxPressure(raw string) (Pressure, bool) {
	var some, full float64
	var haveSome, haveFull bool
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || (f[0] != "some" && f[0] != "full") {
			continue
		}
		key, value, ok := strings.Cut(f[1], "=")
		v, err := strconv.ParseFloat(value, 64)
		if !ok || key != "avg10" || err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			return PressureUnknown, false
		}
		if f[0] == "some" {
			some, haveSome = v, true
		} else {
			full, haveFull = v, true
		}
	}
	if !haveSome || !haveFull {
		return PressureUnknown, false
	}
	switch {
	case full >= 10:
		return PressureCritical, true
	case full >= 2 || some >= 20:
		return PressureWarning, true
	default:
		return PressureNormal, true
	}
}
