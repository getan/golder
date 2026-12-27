//go:build darwin

package resourceguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

func (systemSampler) Processes(ctx context.Context) ([]Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return nil, fmt.Errorf("resourceguard: process list: %w", err)
	}
	out := make([]Process, 0, len(ps))
	for _, p := range ps {
		id := darwinIdentity(&p)
		if id.PID > 1 && id.Start != 0 {
			out = append(out, Process{Identity: id, Parent: int(p.Eproc.Ppid), Group: int(p.Eproc.Pgid)})
		}
	}
	return out, nil
}

func darwinIdentity(p *unix.KinfoProc) Identity {
	if p == nil || p.Proc.P_starttime.Sec <= 0 || p.Proc.P_starttime.Usec < 0 {
		return Identity{}
	}
	return Identity{PID: int(p.Proc.P_pid), Start: uint64(p.Proc.P_starttime.Sec)*1_000_000 + uint64(p.Proc.P_starttime.Usec)}
}

func darwinCurrentIdentity(pid int) (Identity, error) {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return Identity{}, err
	}
	id := darwinIdentity(p)
	if id.PID != pid || id.Start == 0 || p.Eproc.Pcred.P_ruid != uint32(os.Geteuid()) {
		return Identity{}, fmt.Errorf("resourceguard: process identity unavailable")
	}
	return id, nil
}

func (systemSampler) Lookup(ctx context.Context, pid int) (Process, bool, error) {
	if err := ctx.Err(); err != nil {
		return Process{}, false, err
	}
	if pid <= 1 {
		return Process{}, false, fmt.Errorf("resourceguard: invalid process identity")
	}
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// SysctlKinfoProc reports a missing entry as EIO on Darwin. A separate
		// signal-zero probe may prove absence; EPERM is always unknown.
		if probe := unix.Kill(pid, 0); errors.Is(probe, unix.ESRCH) {
			return Process{}, false, nil
		}
		return Process{}, false, fmt.Errorf("resourceguard: process lookup unavailable: %w", err)
	}
	id := darwinIdentity(p)
	if id.PID != pid || id.Start == 0 || p.Eproc.Pcred.P_ruid != uint32(os.Geteuid()) {
		return Process{}, false, fmt.Errorf("resourceguard: process identity unavailable")
	}
	return Process{Identity: id, Parent: int(p.Eproc.Ppid), Group: int(p.Eproc.Pgid)}, true, nil
}

type darwinTaskInfo struct {
	Virtual, Resident, TotalUser, TotalSystem, ThreadsUser, ThreadsSystem   uint64
	Policy, Faults, Pageins, CowFaults, MessagesSent, MessagesReceived      int32
	SyscallsMach, SyscallsUnix, ContextSwitches, Threads, Running, Priority int32
}

var (
	libprocOnce sync.Once
	libprocErr  error
	pidInfo     func(int32, int32, uint64, unsafe.Pointer, int32) int32
)

func loadPIDInfo() error {
	libprocOnce.Do(func() {
		h, err := purego.Dlopen("/usr/lib/libproc.dylib", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			libprocErr = err
			return
		}
		symbol, err := purego.Dlsym(h, "proc_pidinfo")
		if err != nil {
			libprocErr = err
			return
		}
		purego.RegisterFunc(&pidInfo, symbol)
	})
	return libprocErr
}

func (systemSampler) Resident(ctx context.Context, id Identity) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	before, err := darwinCurrentIdentity(id.PID)
	if err != nil || before != id {
		return 0, fmt.Errorf("resourceguard: process identity changed")
	}
	if err := loadPIDInfo(); err != nil {
		return 0, fmt.Errorf("resourceguard: process memory unavailable: %w", err)
	}
	var info darwinTaskInfo
	const procPIDTaskInfo = 4
	size := int32(unsafe.Sizeof(info))
	if n := pidInfo(int32(id.PID), procPIDTaskInfo, 0, unsafe.Pointer(&info), size); n != size {
		return 0, fmt.Errorf("resourceguard: process memory unavailable")
	}
	after, err := darwinCurrentIdentity(id.PID)
	if err != nil || after != id {
		return 0, fmt.Errorf("resourceguard: process identity changed")
	}
	return info.Resident, nil
}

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
