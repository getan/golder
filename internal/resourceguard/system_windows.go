//go:build windows

package resourceguard

import (
	"context"
	"fmt"

	"github.com/shirou/gopsutil/v4/process"
)

func (systemSampler) Processes(ctx context.Context) ([]Process, error) {
	ps, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resourceguard: process list: %w", err)
	}
	out := make([]Process, 0, len(ps))
	for _, p := range ps {
		parent, e1 := p.PpidWithContext(ctx)
		start, e2 := p.CreateTimeWithContext(ctx)
		if e1 == nil && e2 == nil && p.Pid > 1 && start > 0 {
			out = append(out, Process{Identity: Identity{PID: int(p.Pid), Start: uint64(start)}, Parent: int(parent)})
		}
	}
	return out, nil
}

func (systemSampler) Lookup(ctx context.Context, pid int) (Process, bool, error) {
	if pid <= 1 {
		return Process{}, false, fmt.Errorf("resourceguard: invalid process identity")
	}
	exists, err := process.PidExistsWithContext(ctx, int32(pid))
	if err != nil || !exists {
		return Process{}, false, err
	}
	p, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return Process{}, false, err
	}
	parent, e1 := p.PpidWithContext(ctx)
	start, e2 := p.CreateTimeWithContext(ctx)
	if e1 != nil || e2 != nil || start <= 0 {
		return Process{}, false, fmt.Errorf("resourceguard: process identity unavailable")
	}
	return Process{Identity: Identity{PID: pid, Start: uint64(start)}, Parent: int(parent)}, true, nil
}

func (systemSampler) Resident(ctx context.Context, id Identity) (uint64, error) {
	p, err := process.NewProcessWithContext(ctx, int32(id.PID))
	if err != nil {
		return 0, err
	}
	start, err := p.CreateTimeWithContext(ctx)
	if err != nil || start <= 0 || uint64(start) != id.Start {
		return 0, fmt.Errorf("resourceguard: process identity changed")
	}
	info, err := p.MemoryInfoWithContext(ctx)
	if err != nil || info == nil {
		return 0, fmt.Errorf("resourceguard: process memory unavailable: %v", err)
	}
	current, err := process.NewProcessWithContext(ctx, int32(id.PID))
	if err != nil {
		return 0, err
	}
	last, err := current.CreateTimeWithContext(ctx)
	if err != nil || last <= 0 || uint64(last) != id.Start {
		return 0, fmt.Errorf("resourceguard: process identity changed")
	}
	return info.RSS, nil
}

func systemPressure() (Pressure, bool) { return PressureUnknown, false }
