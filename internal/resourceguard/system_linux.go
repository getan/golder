//go:build linux

package resourceguard

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func (systemSampler) Processes(ctx context.Context) ([]Process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("resourceguard: process list: %w", err)
	}
	out := make([]Process, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		p, _, err := linuxProcess(pid)
		if err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func linuxProcess(pid int) (Process, uint64, error) {
	path := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	info, err := os.Stat(path)
	if err != nil {
		return Process{}, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return Process{}, 0, fmt.Errorf("resourceguard: foreign or unknown process owner")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Process{}, 0, err
	}
	p, rss, err := parseLinuxStat(string(data), uint64(os.Getpagesize()))
	if err != nil || p.PID != pid {
		return Process{}, 0, fmt.Errorf("resourceguard: invalid process record")
	}
	return p, rss, nil
}

func (systemSampler) Lookup(ctx context.Context, pid int) (Process, bool, error) {
	if err := ctx.Err(); err != nil {
		return Process{}, false, err
	}
	if pid <= 1 {
		return Process{}, false, fmt.Errorf("resourceguard: invalid process identity")
	}
	p, _, err := linuxProcess(pid)
	if err == nil {
		return p, true, nil
	}
	// An inaccessible proc entry may masquerade as missing inside a sandbox.
	// Only a separate ESRCH probe is treated as proof that the PID is absent.
	if errors.Is(err, os.ErrNotExist) {
		if probe := unix.Kill(pid, 0); errors.Is(probe, unix.ESRCH) {
			return Process{}, false, nil
		}
	}
	return Process{}, false, fmt.Errorf("resourceguard: process lookup unavailable: %w", err)
}

func parseLinuxStat(raw string, pageSize uint64) (Process, uint64, error) {
	open, close := strings.IndexByte(raw, '('), strings.LastIndexByte(raw, ')')
	if open < 1 || close <= open || pageSize == 0 {
		return Process{}, 0, fmt.Errorf("invalid stat")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(raw[:open]))
	if err != nil || pid <= 1 {
		return Process{}, 0, fmt.Errorf("invalid pid")
	}
	fields := strings.Fields(raw[close+1:])
	if len(fields) < 22 {
		return Process{}, 0, fmt.Errorf("short stat")
	}
	parent, e1 := strconv.Atoi(fields[1])
	group, e2 := strconv.Atoi(fields[2])
	start, e3 := strconv.ParseUint(fields[19], 10, 64)
	pages, e4 := strconv.ParseUint(fields[21], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || start == 0 || pages > ^uint64(0)/pageSize {
		return Process{}, 0, fmt.Errorf("invalid stat fields")
	}
	return Process{Identity: Identity{PID: pid, Start: start}, Parent: parent, Group: group}, pages * pageSize, nil
}

func (systemSampler) Resident(ctx context.Context, id Identity) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p, rss, err := linuxProcess(id.PID)
	if err != nil || p.Identity != id {
		return 0, fmt.Errorf("resourceguard: process identity changed or memory unavailable")
	}
	return rss, nil
}

// Linux's PSI is a stall percentage, not available memory. Unknown is explicit
// on kernels without PSI; host available memory remains a separate signal.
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
