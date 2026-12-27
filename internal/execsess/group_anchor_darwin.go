//go:build darwin

package execsess

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// darwinGroupAnchor retains the unreaped direct child that names a process
// group. The trusted owner must not call cmd.Wait except through reap: retaining
// that child prevents its PID from being reused while group signals are sent.
type darwinGroupAnchor struct {
	cmd     *exec.Cmd
	kq      int
	mu      sync.Mutex
	reaping bool
}

// newDarwinGroupAnchor must be called while the guarded bootstrap is blocked,
// before it can exit or run the command. The command must already be started
// in a session whose leader and process-group ID are its own PID.
func newDarwinGroupAnchor(cmd *exec.Cmd) (*darwinGroupAnchor, error) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return nil, errors.New("execsess: invalid group anchor")
	}
	pid := cmd.Process.Pid
	group, err := unix.Getpgid(pid)
	if err != nil || group != pid {
		return nil, fmt.Errorf("execsess: process group identity unavailable")
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("execsess: process exit observation unavailable: %w", err)
	}
	event := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{event}, nil, nil); err != nil {
		_ = unix.Close(kq)
		return nil, fmt.Errorf("execsess: process exit registration unavailable: %w", err)
	}
	return &darwinGroupAnchor{cmd: cmd, kq: kq}, nil
}

func newLaunchGroupAnchor(cmd *exec.Cmd) (launchGroupAnchor, error) {
	return newDarwinGroupAnchor(cmd)
}

func (g *darwinGroupAnchor) SignalOwnedGroup(ctx context.Context, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.signal(force)
}

func (g *darwinGroupAnchor) signal(force bool) error {
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	return g.signalNumber(signal)
}

func (g *darwinGroupAnchor) interrupt() error { return g.signalNumber(unix.SIGINT) }

// verify probes only the still-blocked, unreaped group and has no signal
// effect. A client sandbox that cannot control its own group fails closed.
func (g *darwinGroupAnchor) verify() error { return g.signalNumber(0) }

func (g *darwinGroupAnchor) signalNumber(signal unix.Signal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping {
		return errors.New("execsess: group identity is no longer pinned")
	}
	return unix.Kill(-g.cmd.Process.Pid, signal)
}

// waitExit observes exit without reaping the group leader or releasing its PID.
func (g *darwinGroupAnchor) waitExit(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		events := make([]unix.Kevent_t, 1)
		timeout := unix.NsecToTimespec((200 * time.Millisecond).Nanoseconds())
		n, err := unix.Kevent(g.kq, nil, events, &timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 1 {
			if events[0].Flags&unix.EV_ERROR != 0 {
				return fmt.Errorf("execsess: process exit observation failed: %d", events[0].Data)
			}
			return nil
		}
	}
}

// reap permanently disables group signaling before allowing PID reuse. The
// caller must first finish group cleanup or explicitly report it unknown.
func (g *darwinGroupAnchor) reap() error {
	g.mu.Lock()
	if g.reaping {
		g.mu.Unlock()
		return errors.New("execsess: group anchor already reaped")
	}
	g.reaping = true
	g.mu.Unlock()
	err := g.cmd.Wait()
	_ = unix.Close(g.kq)
	return err
}
