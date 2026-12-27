// Package execsess manages shell sessions: OS processes that outlive a single
// tool call so their output can be polled and their process group controlled
// (interrupt / kill). It is a leaf package depending only on the standard
// library: internal/agenttool adapts sessions to the model tool surface
// (bash / write_stdin) and the cli layer owns lifecycle (kill-on-exit) without
// an import cycle.
//
// A session is created by Manager.Start and lives until it exits, the manager
// prunes it under capacity pressure, or KillAll runs at shutdown. Output is
// streamed into a bounded head+tail buffer, so a chatty command can never grow
// a session without limit; a reader polls the retained window with ReadNew,
// which reports any dropped middle as a single "[truncated N bytes]" marker.
package execsess

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/getan/golder/internal/resourceguard"
)

// maxSessions caps concurrently tracked sessions per manager. It is a var so
// tests can lower the cap without spawning dozens of processes.
var maxSessions = 64

// sessionProtectCount is how many of the most recently used sessions are never
// evicted under capacity pressure (codex protects the 8 newest in its unified
// exec store). It is a var so tests can lower it alongside maxSessions.
var sessionProtectCount = 8

// OutputCapBytes bounds the output retained per session (a head and tail
// window). Retained bytes can briefly reach 1.5x this budget because the tail
// is compacted at 2x its share; the bound is what matters, not the exact size.
const OutputCapBytes = 1 << 20

// Status is a session's lifecycle state.
type Status string

const (
	// StatusRunning means the process is still executing.
	StatusRunning Status = "running"
	// StatusExited means the process finished (successfully or not) or was
	// killed.
	StatusExited Status = "exited"
)

// SandboxInfo records the actual launch envelope and workflow constraints.
// It is descriptive evidence, not a capability or an authorization.
type SandboxInfo struct {
	Envelope            string
	EscalationRequested bool
	Enforced            bool
	Profile             bool
	AutoReview          bool
}

// LaunchGuard is supplied by trusted runtime wiring, never by tool arguments.
// A reservation is acquired before authorization and retained until cleanup.
type LaunchGuard interface {
	AttachPID(context.Context, int) error
	Release(context.Context, func() error) error
	Complete(context.Context) resourceguard.Outcome
	Stop(context.Context, resourceguard.Event) resourceguard.Outcome
}

// GuardedLaunchError distinguishes a refused launch from a partial barrier
// release. A failed release must never be presented as a definite non-execution.
type GuardedLaunchError struct {
	Cause         error
	EffectUnknown bool
}

func (e *GuardedLaunchError) Error() string {
	return fmt.Sprintf("execsess: guarded launch failed; effect_unknown=%t; cleanup may be unconfirmed: %v", e.EffectUnknown, e.Cause)
}

func (e *GuardedLaunchError) Unwrap() error { return e.Cause }

type launchGroupAnchor interface {
	resourceguard.GroupStopper
	verify() error
	interrupt() error
	waitExit(context.Context) error
	reap() error
}

type anchoredLaunchGuard interface {
	LaunchGuard
	RequiresGroupAnchor() bool
	BindGroup(resourceguard.GroupStopper) error
	Quarantine()
	RecheckCleanup(context.Context) (resourceguard.Outcome, error)
}

// StartRequest configures one session spawn.
type StartRequest struct {
	// Command is the original shell command line, kept for display and for
	// callers that need to re-state what a session is running.
	Command string
	// Argv is the executable and its arguments to spawn (for the bash tool,
	// already wrapped for the platform shell and any sandbox runner).
	Argv []string
	// Dir is the working directory; empty uses the process CWD.
	Dir string
	// Prefix is the session id prefix; empty means "bash".
	Prefix string
	// Timeout, when positive, is a hard deadline: the session is killed when
	// it elapses and Snapshot reports TimedOut.
	Timeout time.Duration
	// Cleanup, when non-nil, runs once after the process exits (e.g. removing
	// a generated sandbox profile). It runs even when Start fails.
	Cleanup func()
	// Observer, when non-nil, receives each output chunk as it is written.
	// It is called from the writer goroutine without the session lock, so it
	// must be quick and must not call back into the session.
	Observer func(string)
	// TTY runs the command on a pseudo-terminal: stdin becomes writable with
	// arbitrary input, stdout/stderr are merged by the terminal, and a
	// conventional 24x80 window is reported. The default (false) is the pipe
	// session used for plain commands.
	TTY bool
	// Env holds extra "KEY=VALUE" entries merged into the process environment
	// (after the inherited one). TTY sessions add their own sanitation
	// entries; callers rarely set this directly.
	Env []string
	// Sandbox records how the caller launched this session, for later polls.
	Sandbox SandboxInfo
	// Scope is correlation metadata from trusted run wiring, not authority.
	Scope resourceguard.Scope
	// Guard is optional until the shared guardian is available. When present,
	// the actual command is held behind a fail-closed launch barrier.
	Guard LaunchGuard
	// Context applies only to launch, not to an asynchronous session lifetime.
	Context context.Context
}

// Snapshot is a copy of a session's state at one instant.
type Snapshot struct {
	ID          string
	ExecutionID string
	Command     string
	Dir         string
	TTY         bool
	Sandbox     SandboxInfo
	Scope       resourceguard.Scope
	Guarded     bool
	Resource    *resourceguard.Outcome
	Status      Status
	ExitCode    int
	Err         string
	TimedOut    bool
	Interrupted bool
	Timeout     time.Duration
	StartedAt   time.Time
	FinishedAt  time.Time
}

// WaitMode selects what a Wait call returns early for.
type WaitMode int

const (
	// WaitExit waits for the process to exit or the timeout/ctx to elapse.
	WaitExit WaitMode = iota
	// WaitOutput additionally returns when output newer than the reader's
	// cursor arrived.
	WaitOutput
)

// Manager owns a set of sessions and assigns their ids.
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
	seq      int
	revision uint64
}

// NewManager returns an empty manager.
func NewManager() *Manager {
	return &Manager{sessions: make(map[string]*Session)}
}

// Start spawns req.Argv, registers the session under a fresh id, and returns
// it. When the manager is at capacity it evicts one session first, mirroring
// codex's unified-exec policy: the most recently used sessions are protected,
// then the least recently used exited session is dropped, and only if every
// unprotected session is still running is the least recently used live one
// terminated to make room.
func (m *Manager) Start(req StartRequest) (*Session, error) {
	if len(req.Argv) == 0 {
		cleanup(req)
		return nil, errors.New("execsess: empty argv")
	}
	m.mu.Lock()
	var victim *Session
	if len(m.sessions) >= maxSessions {
		victim = m.pruneLocked()
	}
	if len(m.sessions) >= maxSessions {
		m.mu.Unlock()
		cleanup(req)
		return nil, fmt.Errorf("execsess: too many running sessions (%d)", maxSessions)
	}
	m.seq++
	prefix := req.Prefix
	if prefix == "" {
		prefix = "bash"
	}
	s := newSession(fmt.Sprintf("%s_%d", prefix, m.seq), req)
	s.onStateChange = m.bumpRevision
	m.sessions[s.ID] = s
	m.revision++
	m.mu.Unlock()

	if victim != nil {
		// Terminating the evicted session blocks until its process group is
		// reaped; do it outside the manager lock so concurrent Starts are not
		// serialized behind a signal wait.
		victim.Kill()
	}
	if err := s.start(); err != nil {
		m.mu.Lock()
		delete(m.sessions, s.ID)
		m.revision++
		m.mu.Unlock()
		cleanup(req)
		return nil, err
	}
	return s, nil
}

// Revision returns a monotonically increasing counter for membership or
// lifecycle changes. Callers that cache a manager scan can use it to detect a
// new or exited shell in O(1) without calling List on every UI event.
func (m *Manager) Revision() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.revision
}

func (m *Manager) bumpRevision() {
	m.mu.Lock()
	m.revision++
	m.mu.Unlock()
}

// Get returns the session with the given id, or (nil, false).
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

// List returns snapshots of every tracked session, newest first. Callers use it
// to offer TTY takeover without learning about the manager's mutable map.
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		all = append(all, session)
	}
	m.mu.Unlock()
	out := make([]Snapshot, 0, len(all))
	for _, session := range all {
		out = append(out, session.Snapshot())
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// KillAll terminates every session that is still running. It is the
// shutdown hook drivers call so long-running commands are not orphaned.
func (m *Manager) KillAll() {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.Kill()
	}
}

// pruneLocked picks one session to evict at capacity, removes it from the
// store, and returns it for the caller to terminate (or nil when nothing is
// evictable). The policy mirrors codex's process-store pruning:
//
//  1. The sessionProtectCount most recently used sessions are never touched:
//     a burst of new commands must not evict the session the model is
//     actively polling.
//  2. Among the rest, the least recently used exited session goes first — its
//     process is already gone, so eviction is free.
//  3. Only when every remaining candidate is still running is the least
//     recently used live session terminated. This is codex's LRU fallback;
//     unlike a rejected spawn it keeps the new command running at the cost of
//     a stale one.
//
// Lock held; the returned session is no longer in the store.
func (m *Manager) pruneLocked() *Session {
	if len(m.sessions) == 0 {
		return nil
	}
	type meta struct {
		sess     *Session
		lastUsed time.Time
		exited   bool
	}
	metas := make([]meta, 0, len(m.sessions))
	for _, s := range m.sessions {
		metas = append(metas, meta{sess: s, lastUsed: s.LastUsed(), exited: s.Exited()})
	}
	// Most recently used first, then drop the protected prefix.
	sort.Slice(metas, func(i, j int) bool { return metas[i].lastUsed.After(metas[j].lastUsed) })
	protected := sessionProtectCount
	if protected > len(metas) {
		protected = len(metas)
	}
	// Keep at least the least recently used session evictable even when the
	// cap is smaller than the protect window (tests; production has 64 > 8).
	if protected >= len(metas) && len(metas) > 0 {
		protected = len(metas) - 1
	}
	metas = metas[protected:]

	// Least recently used first among the unprotected.
	sort.Slice(metas, func(i, j int) bool { return metas[i].lastUsed.Before(metas[j].lastUsed) })
	for _, mt := range metas {
		if mt.exited {
			delete(m.sessions, mt.sess.ID)
			m.revision++
			return mt.sess
		}
	}
	if len(metas) > 0 {
		delete(m.sessions, metas[0].sess.ID)
		m.revision++
		return metas[0].sess
	}
	return nil
}

func cleanup(req StartRequest) {
	if req.Guard != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req.Guard.Stop(ctx, resourceguard.Event{})
		cancel()
	}
	if req.Cleanup != nil {
		req.Cleanup()
	}
}

// ttyEnv returns the process environment for a tty session: the inherited
// environment plus the terminal-sanitizing entries codex applies to unified
// exec (plain, colorless output; no pager trickery), with caller overrides
// applied last.
func ttyEnv(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra)+8)
	out = append(out, base...)
	out = append(out,
		"TERM=dumb",
		"NO_COLOR=1",
		"COLORTERM=",
		"PAGER=cat",
		"GIT_PAGER=cat",
		"GH_PAGER=cat",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	)
	out = append(out, extra...)
	return out
}

// Session is one managed process: its identity, bounded output, and state.
// All fields are guarded by mu; the process's writers, readers, and controls
// may touch it concurrently.
type Session struct {
	// ID is the stable handle (e.g. "bash_2") callers address.
	ID string
	// Command is the original shell command line.
	Command string
	// StartedAt is when the session was registered.
	StartedAt time.Time

	// executionID distinguishes reused short handles across manager lifetimes;
	// it is a correlation identifier, not authority to operate the session.
	executionID string
	argv        []string
	dir         string
	timeout     time.Duration
	observer    func(string)
	tty         bool
	env         []string
	sandbox     SandboxInfo
	scope       resourceguard.Scope
	guard       LaunchGuard
	launchCtx   context.Context
	groupAnchor launchGroupAnchor

	mu     sync.Mutex
	cmd    *exec.Cmd
	pid    int
	tree   uintptr // Windows job object; always 0 on Unix
	buf    *headTailBuffer
	cursor int64
	status Status
	// onStateChange is owned by the Manager that registered this session. It is
	// called after a terminal state transition so cached manager snapshots can
	// be invalidated without polling every session.
	onStateChange func()
	exitCode      int
	errMsg        string
	resource      *resourceguard.Outcome
	timedOut      bool
	stopped       bool
	finished      time.Time
	cleanup       func()
	// lastUsed is when the session was last interacted with (spawn, poll,
	// write, or interrupt). It drives LRU eviction at capacity.
	lastUsed time.Time
	// master is the pty master file for tty sessions, nil otherwise; pumpDone
	// closes once the master pump has drained after the process exits.
	master   *os.File
	pumpDone chan struct{}
	// interrupts counts write-interrupts (Ctrl-C) delivered to the session:
	// the first sends SIGINT, a second escalates to Kill.
	interrupts     int
	notify         chan struct{}
	exitedCh       chan struct{}
	nextSubscriber uint64
	subscribers    map[uint64]chan []byte
}

func newSession(id string, req StartRequest) *Session {
	return &Session{
		ID:          id,
		executionID: rand.Text(),
		Command:     req.Command,
		StartedAt:   time.Now(),
		argv:        req.Argv,
		dir:         req.Dir,
		timeout:     req.Timeout,
		observer:    req.Observer,
		tty:         req.TTY,
		env:         req.Env,
		sandbox:     req.Sandbox,
		scope:       req.Scope,
		guard:       req.Guard,
		launchCtx:   req.Context,
		buf:         newHeadTailBuffer(OutputCapBytes),
		status:      StatusRunning,
		cleanup:     req.Cleanup,
		lastUsed:    time.Now(),
		notify:      make(chan struct{}, 1),
		exitedCh:    make(chan struct{}),
		subscribers: make(map[uint64]chan []byte),
	}
}

// start spawns the process and begins reaping it.
func (s *Session) start() error {
	cmd := exec.Command(s.argv[0], s.argv[1:]...)
	var barrier *launchBarrier
	if s.guard != nil {
		var err error
		cmd, barrier, err = guardedCommand(s.argv)
		if err != nil {
			return err
		}
		defer barrier.abort()
		cmd.WaitDelay = 2 * time.Second
	}
	if s.dir != "" {
		cmd.Dir = s.dir
	}
	var slave *os.File
	if s.tty {
		master, sl, err := openPTY()
		if err != nil {
			return err
		}
		slave = sl
		s.master = master
		s.pumpDone = make(chan struct{})
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave
		// A session (setsid + controlling terminal) is what makes the slave a
		// tty for job control; the process group equals the session leader, so
		// group-wide signals below still reach forked children.
		configureTTYProcess(cmd)
		cmd.Env = ttyEnv(os.Environ(), s.env)
	} else {
		configurePipeProcess(cmd)
		// Both streams append to the same bounded buffer through Write, so
		// output ordering is best-effort exactly as it is on a terminal.
		cmd.Stdout = s
		cmd.Stderr = s
		if len(s.env) > 0 {
			cmd.Env = append(os.Environ(), s.env...)
		}
	}
	if err := cmd.Start(); err != nil {
		if s.master != nil {
			s.master.Close()
		}
		if slave != nil {
			slave.Close()
		}
		return err
	}
	if barrier != nil {
		ctx := s.launchCtx
		if ctx == nil {
			ctx = context.Background()
		}
		err := barrier.parentStarted()
		if binder, ok := s.guard.(anchoredLaunchGuard); err == nil && ok && binder.RequiresGroupAnchor() {
			s.groupAnchor, err = newLaunchGroupAnchor(cmd)
			if err == nil {
				err = s.groupAnchor.verify()
			}
			if err == nil {
				err = binder.BindGroup(s.groupAnchor)
			}
		}
		if err == nil {
			err = s.guard.AttachPID(ctx, cmd.Process.Pid)
		}
		releaseAttempted := false
		if err == nil {
			err = s.guard.Release(ctx, func() error {
				releaseAttempted = true
				return barrier.release()
			})
		}
		if err != nil {
			barrier.abort()
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.guard.Stop(cleanupCtx, resourceguard.Event{})
			cancel()
			if s.groupAnchor != nil {
				// Keep the leader unreaped until group signaling has stopped. If
				// exit cannot be observed, retain the anchor in the background.
				reapAndRecheck := func() {
					_ = s.groupAnchor.reap()
					if guard, ok := s.guard.(anchoredLaunchGuard); ok {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						_, _ = guard.RecheckCleanup(ctx)
						cancel()
					}
				}
				waitCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
				waitErr := s.groupAnchor.waitExit(waitCtx)
				stop()
				if waitErr == nil {
					reapAndRecheck()
				} else {
					if !errors.Is(waitErr, context.DeadlineExceeded) {
						if guard, ok := s.guard.(anchoredLaunchGuard); ok {
							guard.Quarantine()
						}
					}
					go func() {
						if s.groupAnchor.waitExit(context.Background()) == nil {
							reapAndRecheck()
						}
					}()
				}
			} else {
				// The unreaped bootstrap is our direct child. Never wait forever
				// if a partial release may already have started user code.
				_ = cmd.Process.Kill()
				done := make(chan struct{})
				go func() { _ = cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
				}
			}
			if s.master != nil {
				_ = s.master.Close()
			}
			if slave != nil {
				_ = slave.Close()
			}
			return &GuardedLaunchError{Cause: err, EffectUnknown: releaseAttempted}
		}
	}
	if slave != nil {
		// The child holds the slave as its stdio + controlling terminal; the
		// parent must drop its copy so the master sees EOF/EIO when the child
		// has fully exited.
		slave.Close()
	}
	s.mu.Lock()
	s.cmd = cmd
	s.pid = cmd.Process.Pid
	s.mu.Unlock()
	s.attachProcessTree(cmd)
	if s.tty {
		go s.pump()
	}
	go s.reap(cmd)
	if s.timeout > 0 {
		go s.enforceTimeout()
	}
	return nil
}

// attachProcessTree records the platform tree handle for a started child.
// Windows binds the child to a job object; Unix has no second handle here and
// keeps using the process group configured before Start.
func (s *Session) attachProcessTree(cmd *exec.Cmd) {
	tree := newProcessTree(cmd)
	if tree == 0 {
		return
	}
	s.mu.Lock()
	s.tree = tree
	s.mu.Unlock()
}

// closeTree closes the platform tree handle exactly once. On Windows closing
// the job kills every process still attached to it; on Unix it is a no-op.
func (s *Session) closeTree() {
	s.mu.Lock()
	tree := s.tree
	s.tree = 0
	s.mu.Unlock()
	closeProcessTree(tree)
}

// reap waits for the process and records its terminal state.
func (s *Session) reap(cmd *exec.Cmd) {
	var err error
	var resource *resourceguard.Outcome
	if s.groupAnchor != nil {
		observationErr := s.groupAnchor.waitExit(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if observationErr != nil {
			if guard, ok := s.guard.(anchoredLaunchGuard); ok {
				guard.Quarantine()
			}
			outcome := s.guard.Stop(ctx, resourceguard.Event{})
			outcome.Cleanup.Unknown = true
			outcome.Cleanup.Errors = append(outcome.Cleanup.Errors, observationErr.Error())
			cancel()
			// Do not reap a potentially live anchor or report an exit that was
			// never observed. Keep the reservation and session visible as unknown.
			s.mu.Lock()
			s.resource = &outcome
			s.mu.Unlock()
			if s.onStateChange != nil {
				s.onStateChange()
			}
			return
		}
		outcome := s.guard.Complete(ctx)
		cancel()
		err = s.groupAnchor.reap()
		if guard, ok := s.guard.(anchoredLaunchGuard); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if checked, checkErr := guard.RecheckCleanup(ctx); checkErr == nil {
				outcome = checked
			} else {
				outcome.Cleanup.Unknown = true
				outcome.Cleanup.Errors = append(outcome.Cleanup.Errors, checkErr.Error())
			}
			cancel()
		}
		resource = &outcome
	} else {
		err = cmd.Wait()
	}
	s.closeTree()
	if s.guard != nil && resource == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		outcome := s.guard.Complete(ctx)
		cancel()
		resource = &outcome
	}
	exitCode := 0
	errMsg := ""
	if err != nil {
		exitCode = -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		}
		errMsg = err.Error()
	}
	s.mu.Lock()
	s.status = StatusExited
	s.exitCode = exitCode
	s.errMsg = errMsg
	s.resource = resource
	s.finished = time.Now()
	cleanupFn := s.cleanup
	s.cleanup = nil
	s.mu.Unlock()
	if s.onStateChange != nil {
		s.onStateChange()
	}
	if s.pumpDone != nil {
		// Wait for the pty pump to drain the post-exit bytes (EOF/EIO), with a
		// short cap so a stray master writer cannot pin reaping (codex uses the
		// same 50ms close-wait bound).
		select {
		case <-s.pumpDone:
		case <-time.After(terminationGracePeriod):
		}
	}
	if cleanupFn != nil {
		cleanupFn()
	}
	close(s.exitedCh)
}

// pump copies the pty master into the session's bounded output buffer until
// the terminal closes (EOF or EIO after the last slave holder exits).
func (s *Session) pump() {
	defer close(s.pumpDone)
	defer s.master.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := s.master.Read(buf)
		if n > 0 {
			_, _ = s.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// IsTTY reports whether the session runs on a pseudo-terminal (its stdin is
// writable with arbitrary input).
func (s *Session) IsTTY() bool { return s.tty }

// SendInput writes raw bytes to a tty session's stdin (for example a line of
// input, or a bare "\n" as an Enter keypress). It fails for pipe sessions and
// for sessions that have already exited. The echo of the input appears in the
// session output, exactly as it would on a terminal.
func (s *Session) SendInput(text string) error {
	s.touch()
	s.mu.Lock()
	master := s.master
	running := s.status == StatusRunning
	s.mu.Unlock()
	if !s.tty || master == nil {
		return errors.New("execsess: session has no tty")
	}
	if !running {
		return errors.New("execsess: session has exited")
	}
	_, err := master.WriteString(text)
	return err
}

// Resize updates a live TTY session's window size. Pipe sessions reject it.
func (s *Session) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 {
		return fmt.Errorf("execsess: invalid tty size %dx%d", cols, rows)
	}
	s.mu.Lock()
	master := s.master
	running := s.status == StatusRunning
	s.mu.Unlock()
	if !s.tty || master == nil {
		return errors.New("execsess: session has no tty")
	}
	if !running {
		// A terminal may attach after exit to inspect retained output. There is
		// no child to notify, but resizing the local emulator should not make the
		// connection fail before it reads that history.
		return nil
	}
	return resizePTY(master, cols, rows)
}

// enforceTimeout kills the session once its hard deadline elapses.
func (s *Session) enforceTimeout() {
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	select {
	case <-s.exitedCh:
		return
	case <-timer.C:
	}
	s.mu.Lock()
	if s.status == StatusRunning {
		s.timedOut = true
	}
	s.mu.Unlock()
	s.Kill()
}

// Write implements io.Writer: it appends one output chunk to the bounded
// buffer, forwards it to the observer (if any), and wakes waiting readers.
func (s *Session) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	obs := s.observer
	streams := make([]chan []byte, 0, len(s.subscribers))
	for _, stream := range s.subscribers {
		streams = append(streams, stream)
	}
	s.mu.Unlock()
	if obs != nil {
		obs(string(p))
	}
	for _, stream := range streams {
		chunk := append([]byte(nil), p...)
		select {
		case stream <- chunk:
		default:
			// A terminal view must never backpressure the process. Its next frame
			// still has the bounded retained history from Subscribe's initial copy.
		}
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return len(p), nil
}

// Subscribe attaches a read/write connection to a TTY session without taking
// ownership of its process. Closing the connection detaches the view; it does
// not kill the command.
func (s *Session) Subscribe() (io.ReadWriteCloser, error) {
	if !s.IsTTY() {
		return nil, errors.New("execsess: session has no tty")
	}
	s.mu.Lock()
	s.nextSubscriber++
	id := s.nextSubscriber
	stream := make(chan []byte, 256)
	s.subscribers[id] = stream
	initial := s.outputLocked()
	s.mu.Unlock()
	return newSessionConnection(s, id, stream, initial), nil
}

func (s *Session) outputLocked() []byte {
	head, tail, omitted, _ := s.buf.readFrom(0)
	var out strings.Builder
	out.Write(head)
	if omitted > 0 {
		fmt.Fprintf(&out, "\n[truncated %d bytes]\n", omitted)
	}
	out.Write(tail)
	return []byte(out.String())
}

// ReadNew returns output produced since the previous ReadNew, inserting a
// "[truncated N bytes]" marker where the bounded buffer dropped a middle
// region. It advances the reader cursor.
func (s *Session) ReadNew() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	head, tail, omitted, next := s.buf.readFrom(s.cursor)
	s.cursor = next
	if omitted == 0 {
		return string(head) + string(tail)
	}
	var b strings.Builder
	b.Write(head)
	fmt.Fprintf(&b, "\n[truncated %d bytes]\n", omitted)
	b.Write(tail)
	return b.String()
}

// SetObserver replaces the output observer. Passing nil detaches it; an
// in-flight call for a chunk already being written may still complete.
func (s *Session) SetObserver(fn func(string)) {
	s.mu.Lock()
	s.observer = fn
	s.mu.Unlock()
}

// Snapshot returns a copy of the session's current state.
func (s *Session) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var resource *resourceguard.Outcome
	if s.resource != nil {
		copy := *s.resource
		copy.Cleanup.Remaining = slices.Clone(copy.Cleanup.Remaining)
		copy.Cleanup.Errors = slices.Clone(copy.Cleanup.Errors)
		resource = &copy
	}
	return Snapshot{
		ID:          s.ID,
		ExecutionID: s.executionID,
		Command:     s.Command,
		Dir:         s.dir,
		TTY:         s.tty,
		Sandbox:     s.sandbox,
		Scope:       s.scope,
		Guarded:     s.guard != nil,
		Resource:    resource,
		Status:      s.status,
		ExitCode:    s.exitCode,
		Err:         s.errMsg,
		TimedOut:    s.timedOut,
		Interrupted: s.stopped || s.interrupts > 0,
		Timeout:     s.timeout,
		StartedAt:   s.StartedAt,
		FinishedAt:  s.finished,
	}
}

// RetainedOutput returns the bounded head and tail without advancing the reader.
func (s *Session) RetainedOutput() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	head, tail, omitted, _ := s.buf.readFrom(0)
	if omitted == 0 {
		return string(head) + string(tail)
	}
	return string(head) + fmt.Sprintf("\n[truncated %d bytes]\n", omitted) + string(tail)
}

// TailOutput returns up to maxBytes from the end of the retained output
// without moving the ReadNew cursor. It is a read-only preview for observers
// such as the TUI background task panel, which must not consume output that
// the model's write_stdin polling still needs.
func (s *Session) TailOutput(maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	from := s.buf.written() - int64(maxBytes)
	if from < 0 {
		from = 0
	}
	head, tail, omitted, _ := s.buf.readFrom(from)
	var b strings.Builder
	if omitted > 0 {
		fmt.Fprintf(&b, "[truncated %d bytes]\n", omitted)
	}
	b.Write(head)
	b.Write(tail)
	out := b.String()
	if omitted == 0 && from > 0 {
		// A byte-bounded cut can land inside a multi-byte rune.
		for len(out) > 0 && !utf8.RuneStart(out[0]) {
			out = out[1:]
		}
	}
	return out
}

// Exited reports whether the process has finished.
func (s *Session) Exited() bool {
	select {
	case <-s.exitedCh:
		return true
	default:
		return false
	}
}

// LastUsed reports when the session was last interacted with: its spawn or the
// latest poll / write / interrupt. Capacity eviction treats the most recently
// used sessions as the ones worth keeping.
func (s *Session) LastUsed() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUsed
}

// touch refreshes the session's LRU position. Called on explicit interaction
// (a wait poll, a stdin write, or an interrupt), never on process output, so
// an idle-but-still-relevant session is not kept hot by a chatty command.
func (s *Session) touch() {
	s.mu.Lock()
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

// Wait blocks until the process exits, the deadline elapses, or ctx is done.
// With WaitOutput it also returns once output newer than the reader's cursor
// arrived. It reports whether the process has exited.
func (s *Session) Wait(ctx context.Context, d time.Duration, mode WaitMode) bool {
	s.touch()
	if s.Exited() {
		return true
	}
	if d < 0 {
		d = 0
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-s.exitedCh:
			return true
		case <-ctx.Done():
			return s.Exited()
		case <-timer.C:
			return s.Exited()
		case <-s.notify:
			if mode == WaitOutput && s.PendingOutput() {
				return s.Exited()
			}
		}
	}
}

// PendingOutput reports whether unread output is buffered.
func (s *Session) PendingOutput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.written() > s.cursor
}

// Interrupt delivers Ctrl-C to the session: the first call sends SIGINT to the
// process group; a second escalates to Kill so a process that ignores SIGINT
// cannot pin the session forever.
func (s *Session) Interrupt() {
	s.touch()
	s.mu.Lock()
	if s.status != StatusRunning {
		s.mu.Unlock()
		return
	}
	s.interrupts++
	first := s.interrupts == 1
	pid := s.pid
	anchor := s.groupAnchor
	s.mu.Unlock()
	if first && anchor != nil {
		if anchor.interrupt() == nil {
			return
		}
		// Never fall back to a bare group ID after an anchored signal fails.
		s.Kill()
		return
	}
	if first && pid > 0 && interruptProcessGroup(pid) {
		return
	}
	s.Kill()
}

// Kill terminates the process group: SIGTERM, a short grace period, then
// SIGKILL. It blocks until the process has been reaped.
func (s *Session) Kill() {
	s.mu.Lock()
	pid := s.pid
	var proc *os.Process
	if s.cmd != nil {
		proc = s.cmd.Process
	}
	running := s.status == StatusRunning
	anchor := s.groupAnchor
	guard := s.guard
	if running {
		s.stopped = true
	}
	s.mu.Unlock()
	if !running {
		return
	}
	if anchor != nil {
		if guard != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			guard.Stop(ctx, resourceguard.Event{})
			cancel()
		}
		// If cleanup cannot be confirmed, leave the session tracked as running
		// rather than signal a potentially reused process-group ID or hang.
		select {
		case <-s.exitedCh:
		case <-time.After(5 * time.Second):
		}
		return
	}
	if pid > 0 && terminateProcessGroup(pid) {
		select {
		case <-s.exitedCh:
			return
		case <-time.After(terminationGracePeriod):
		}
	}
	if pid > 0 {
		killProcessGroup(pid)
	}
	s.closeTree()
	if proc != nil {
		_ = proc.Kill()
	}
	<-s.exitedCh
}

// headTailBuffer retains a stable prefix (head) and the most recent suffix
// (tail) of everything written, dropping the middle once the budget is
// exceeded. The tail is compacted at 2x its share, so retained bytes stay
// between 1x and 1.5x the configured cap — the bound matters (a chatty session
// must not grow without limit), the exact number does not.
type headTailBuffer struct {
	head    []byte
	tail    []byte
	headMax int
	tailMax int
	total   int64
}

func newHeadTailBuffer(capBytes int) *headTailBuffer {
	head := capBytes / 2
	return &headTailBuffer{headMax: head, tailMax: capBytes - head}
}

// Write appends p, keeping the head and tail windows bounded.
func (b *headTailBuffer) Write(p []byte) {
	b.total += int64(len(p))
	if room := b.headMax - len(b.head); room > 0 {
		if len(p) <= room {
			b.head = append(b.head, p...)
			return
		}
		b.head = append(b.head, p[:room]...)
		p = p[room:]
	}
	b.tail = append(b.tail, p...)
	if b.tailMax > 0 && len(b.tail) > 2*b.tailMax {
		b.tail = append(b.tail[:0:0], b.tail[len(b.tail)-b.tailMax:]...)
	}
}

// written returns the absolute number of bytes ever written.
func (b *headTailBuffer) written() int64 { return b.total }

// readFrom returns the retained bytes at absolute offset from, the number of
// dropped bytes between the returned head and tail, and the next offset to
// resume from.
func (b *headTailBuffer) readFrom(from int64) (head, tail []byte, omitted int64, next int64) {
	next = b.total
	if from < 0 {
		from = 0
	}
	if from >= b.total {
		return nil, nil, 0, next
	}
	if from < int64(len(b.head)) {
		head = b.head[from:]
		from = int64(len(b.head))
	}
	droppedEnd := b.total - int64(len(b.tail))
	if from < droppedEnd {
		omitted = droppedEnd - from
		from = droppedEnd
	}
	if from < b.total {
		tail = b.tail[from-droppedEnd:]
	}
	return head, tail, omitted, next
}
