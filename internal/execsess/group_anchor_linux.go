//go:build linux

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

// linuxGroupAnchor observes the unreaped direct child through a pidfd. The
// caller must never call cmd.Wait except through reap: the unreaped leader pins
// the numeric process-group identity until all group signals have completed.
type linuxGroupAnchor struct {
	cmd     *exec.Cmd
	pidfd   int
	mu      sync.Mutex
	reaping bool
}

func newLaunchGroupAnchor(cmd *exec.Cmd) (launchGroupAnchor, error) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return nil, errors.New("execsess: invalid group anchor")
	}
	pid := cmd.Process.Pid
	group, err := unix.Getpgid(pid)
	if err != nil || group != pid {
		return nil, errors.New("execsess: process group identity unavailable")
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("execsess: stable process observation unavailable: %w", err)
	}
	return &linuxGroupAnchor{cmd: cmd, pidfd: fd}, nil
}

func (g *linuxGroupAnchor) SignalOwnedGroup(ctx context.Context, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	return g.signal(signal)
}

func (g *linuxGroupAnchor) interrupt() error { return g.signal(unix.SIGINT) }

func (g *linuxGroupAnchor) verify() error { return g.signal(0) }

func (g *linuxGroupAnchor) signal(signal unix.Signal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping {
		return errors.New("execsess: group identity is no longer pinned")
	}
	return unix.Kill(-g.cmd.Process.Pid, signal)
}

func (g *linuxGroupAnchor) waitExit(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fds := []unix.PollFd{{Fd: int32(g.pidfd), Events: unix.POLLIN}}
		_, err := unix.Poll(fds, int((200*time.Millisecond)/time.Millisecond))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return errors.New("execsess: process exit observation unavailable")
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			return nil
		}
	}
}

func (g *linuxGroupAnchor) reap() error {
	g.mu.Lock()
	if g.reaping {
		g.mu.Unlock()
		return errors.New("execsess: group anchor already reaped")
	}
	g.reaping = true
	g.mu.Unlock()
	err := g.cmd.Wait()
	_ = unix.Close(g.pidfd)
	return err
}
