package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/term"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/terminalstate"
)

// Run starts the full-screen TUI and blocks until the user quits (Ctrl+C /
// Ctrl+D) or the program errors. It is the full-screen counterpart to repl.Run:
// cmd/golder's dispatch calls it on the (no prompt + TTY + no --no-tui) path and
// maps its error to the process exit code. The requested screen mode (alternate
// or inline) is applied via the View returned by the root Model, so a clean
// return here restores the terminal to the user's prior scrollback.
func Run(opts Options) (runErr error) {
	// main initializes this before any startup work. Calling it again here is
	// idempotent and keeps direct tui.Run callers (tests, embedders) working.
	if err := diagtrace.InitFromEnv(); err != nil {
		fmt.Fprintf(os.Stderr, "golder: TUI timing trace disabled: %v\n", err)
	}
	trace := newTimingTrace(diagtrace.Process())
	defer trace.close()
	in := newDisconnectInput(os.Stdin)
	terminal, err := terminalstate.Capture(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, terminal.Restore()) }()
	if trace != nil {
		defer trace.trace.Recover("tui.run")
		restore := uv.SetInputObserver(func(e uv.InputObservation) {
			diagtrace.Event("input", "%s bytes=%d events=%d consumed=%d type=%s failed=%t duration=%s", e.Phase, e.Bytes, e.Events, e.Consumed, e.Type, e.Failed, e.Duration)
		})
		defer restore()
	}
	trace.event("session begin")
	// Assemble the session (store, resume-or-fresh context, live config) before
	// entering the alt-screen, mirroring repl.Run: a store/resume failure is a
	// clean pre-launch error rather than a broken interactive session.
	s, history, err := newRunSession(opts)
	trace.event("session end failed=%t", err != nil)
	if err != nil {
		return err
	}
	defer func() {
		if s.writer != nil {
			s.writer.Release()
		}
	}()
	// Kill still-running shell sessions (bash_ids) on exit so long-running
	// commands are not orphaned when the TUI quits.
	defer run.KillShellSessions(opts.Tools)
	defer agenttool.ClosePaneAgent(opts.Tools)
	defer s.stopComputer()
	defer func() { runErr = errors.Join(runErr, s.shutdownSwarm()) }()
	// Clear this pane's agent in the multiplexer around it (tuios or herdr) on
	// the way out, and flush the release before the process exits. Deferred
	// here rather than at the three quit call sites because every path out of
	// the program returns through this line.
	defer s.hostClose()
	defer func() {
		// On an early quit, cancel the pending run and wait for its initial
		// save before tearing down the session or releasing its writer lock.
		if s.promptSaved != nil {
			s.interrupt()
			<-s.promptSaved
		}
	}()
	prepareTerminalPalette(startupQueriesDisabled())
	trace.event("model begin")
	m := newModelForSession(opts, s).withSession(s, history)
	stopUpdates := m.startUpdateMonitor()
	defer stopUpdates()
	trace.event("model end trust_pending=%t logo_running=%t", m.pendingTrust, m.logoRunning)
	model, programOpts := trace.program(m, in)
	if shouldWrapTUIInput(trace, os.Stdin) {
		programOpts = append(programOpts, tea.WithInput(in))
	}
	compatMode, err := parseSSHCompatMode(opts.SSHCompat)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.SSHCompat) == "" && m.remoteTerminal {
		compatMode = sshCompatCoalesce
	}
	var output io.Writer = os.Stdout
	if trace != nil {
		output = timingOutput{File: os.Stdout, trace: trace}
	}
	var flushers []func() error
	if compatMode == sshCompatVT {
		cols, rows := 0, 0
		if w, h, err := term.GetSize(os.Stdout.Fd()); err == nil {
			cols, rows = w, h
		}
		coalescer := newSSHCompatWriter(os.Stdout, output, rows, sshCompatCoalesce, m.remoteTerminal)
		output = coalescer
		flushers = append(flushers, coalescer.Flush)
		proxy := newVTProxy(output, cols, rows, func() (int, int, error) {
			return term.GetSize(os.Stdout.Fd())
		})
		output = proxy
		flushers = append(flushers, proxy.Close)
	} else if compatMode != sshCompatOff {
		rows := 0
		if _, height, err := term.GetSize(os.Stdout.Fd()); err == nil {
			rows = height
		}
		compat := newSSHCompatWriter(os.Stdout, output, rows, compatMode, m.remoteTerminal)
		output = compat
		flushers = append(flushers, compat.Flush)
	}
	if m.noTerminalQueries {
		filtered := &queryOutput{File: os.Stdout, sink: output}
		output = filtered
		flushers = append(flushers, func() error {
			err := filtered.Flush()
			trace.event("query output flush failed=%t", err != nil)
			return err
		})
	}
	defer func() {
		for i := len(flushers) - 1; i >= 0; i-- {
			if err := flushers[i](); err != nil {
				runErr = errors.Join(runErr, fmt.Errorf("flush TUI output: %w", err))
			}
		}
	}()
	// This option is appended last so it owns the final sink even when
	// trace.program already supplied a timing output option.
	programOpts = append(programOpts, tea.WithOutput(output))
	p := tea.NewProgram(model, programOpts...)
	// The scheduler's one wake timer delivers through the program, not through
	// a run channel: a reminder that comes due while the session is idle has no
	// run to drain it, and Program.Send is the only seam valid in both states.
	if s.wake != nil {
		s.wake.bind(func(msg tea.Msg) { p.Send(msg) })
		defer s.wake.Close()
		s.wake.Arm()
	}
	trace.event("program constructed")
	trace.event("program begin")
	_, err = p.Run()
	err = inputCloseError(err, in)
	trace.event("program end failed=%t error_class=%s", err != nil, programErrorClass(err))
	return err
}

// shouldWrapTUIInput is the non-trace input decision. A redirected stdin is
// deliberately left to Bubble Tea's /dev/tty fallback; wrapping it there would
// observe the pipe's EOF and falsely report a disconnected terminal.
func shouldWrapTUIInput(trace *timingTrace, file *os.File) bool {
	return trace == nil && file != nil && term.IsTerminal(file.Fd())
}
