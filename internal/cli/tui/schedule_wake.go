package tui

import (
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
)

// The scheduler is otherwise pull-based: due reminders ride the follow-up seam
// when a run settles. An idle session never settles again, so a reminder that
// comes due while the operator is away waits for the next keystroke (2026-12-11:
// sched-1 came due at 08:15Z and was only seen when the operator typed at
// 08:31Z). The GUI arms a wake timer from Schedule.NextFire for this reason;
// the TUI needs the same seam.

// scheduleWakeMsg wakes the model at the instant a reminder becomes due.
type scheduleWakeMsg struct{}

// scheduleSource is the part of agenttool.Schedule the timer needs. Keeping it
// narrow lets the timer tests use a fixed clock without a full tool set.
type scheduleSource interface {
	NextFire() (time.Time, bool)
}

// scheduleWake is the session's single wake timer. It lives on runSession
// rather than on Model because Model is a value that Update copies: a timer
// field there would be duplicated by every keystroke, and no generation could
// stop the copies. runSession is one pointer for the session's lifetime, so it
// owns exactly one live timer.
type scheduleWake struct {
	mu      sync.Mutex
	sched   scheduleSource
	deliver func(tea.Msg)
	timer   *time.Timer
	armedAt time.Time
	hasAt   bool
	closed  bool
}

func newScheduleWake(sched scheduleSource) *scheduleWake {
	return &scheduleWake{sched: sched}
}

// bind points delivery at the Bubble Tea program's Send. Program.Send is the
// only delivery seam that is valid both inside and outside a run; a per-run
// event channel would drop an idle wake because nothing drains it after the
// run ends.
func (w *scheduleWake) bind(deliver func(tea.Msg)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.hasAt = false
	w.deliver = deliver
}

// Arm points the single timer at the earliest pending reminder and stops any
// previous one, so exactly one wake is ever pending. It always recomputes: a
// reminder created during a run can be earlier than the one already armed, and
// keeping the old timer would delay it.
func (w *scheduleWake) Arm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.sched == nil {
		return
	}
	next, ok := w.sched.NextFire()
	if !ok {
		if w.timer != nil {
			w.timer.Stop()
		}
		w.timer, w.hasAt = nil, false
		return
	}
	// Arm runs after every message now; an unchanged target must not churn the
	// one timer (each Stop/AfterFunc pair leaves a goroutine waiting to expire).
	if w.timer != nil && w.hasAt && w.armedAt.Equal(next) {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	delay := time.Until(next)
	if delay <= 0 {
		// A due reminder fires immediately; the floor only keeps a clock that
		// disagrees with TakeDue from spinning the timer.
		delay = time.Millisecond
	}
	w.timer, w.armedAt, w.hasAt = time.AfterFunc(delay, w.fire), next, true
}

// fire delivers outside the lock: delivery starts a run, whose settle re-arms
// through Arm and must not deadlock on this mutex.
func (w *scheduleWake) fire() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.timer = nil
	w.hasAt = false
	deliver := w.deliver
	w.mu.Unlock()
	if deliver != nil {
		deliver(scheduleWakeMsg{})
	}
}

// Close stops the timer for good, so a reminder cannot wake a torn-down UI.
func (w *scheduleWake) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.hasAt = false
}

// scheduleNow uses the scheduler's clock (tests pin it) with the wall clock as
// the production default, matching Schedule.clock.
func (m Model) scheduleNow() time.Time {
	if m.session != nil && m.session.schedule != nil && m.session.schedule.Now != nil {
		return m.session.schedule.Now()
	}
	return time.Now()
}

// takeDueScheduled removes and returns every reminder due now. Both delivery
// paths go through TakeDue, so the timer and the settle pull can never deliver
// the same reminder twice.
func (m *Model) takeDueScheduled() []string {
	if m.session == nil || m.session.schedule == nil {
		return nil
	}
	return m.session.schedule.TakeDue(m.scheduleNow())
}

// handleScheduleWake starts an idle run for the reminders that came due. A run
// already in flight needs no push: its settle pulls the same reminders through
// FollowUpMessages, so a busy wake must not re-arm. Re-arming there would point
// the timer at the same past instant (TakeDue has not run), and the wake would
// fire again immediately, spinning until the run ends.
func (m Model) handleScheduleWake() (tea.Model, tea.Cmd) {
	if !m.canStartScheduledRun() {
		// The reminder is not consumed: it stays due, and the next idle surface
		// that passes the same check will deliver it. Re-arming here would spin
		// on an already-due instant while the blocker is still up.
		return m, nil
	}
	prompts := m.takeDueScheduled()
	if len(prompts) == 0 {
		// Nothing was due after all (the settle pull won the race): arm for the
		// next instant, which TakeDue guarantees is in the future.
		m.armScheduleWake()
		return m, nil
	}
	// Queue every prompt after the first: the run loop drains the queue as
	// steering input, exactly like a message typed mid-run.
	for _, prompt := range prompts[1:] {
		m.steerQ.push(prompt)
	}
	// The transcript shows the reminder exactly as if the operator had typed
	// it: a scheduled prompt is an ordinary user turn.
	m.transcript.addUser(prompts[0])
	m.remoteEcho("\n> " + prompts[0] + "\n")
	m.relayout()
	// The run started here covers the remaining queued prompts: its settle
	// delivers them through the follow-up seam and re-arms at run end.
	return m.startPrompt(prompts[0])
}

// canStartScheduledRun reports whether an autonomous reminder turn may start
// now. It is deliberately stricter than "not running": a trust question,
// approval, operator-only wizard or remote pairing owns the keyboard, and a
// reminder must not replace that surface or start a hidden run beneath it.
func (m Model) canStartScheduledRun() bool {
	if m.running || m.resume.pending || m.sessionOpCancel != nil {
		return false
	}
	if m.pendingTrust || m.approval.active || m.swarm.confirmation != nil || m.remoteStarting {
		return false
	}
	if m.session != nil && m.session.remote != nil && m.session.remote.pairing {
		return false
	}
	return !m.privateOperation()
}

// privateOperation reports whether an operator-only surface is open: its
// content may hold credentials and none of it is sent to the model or saved.
func (m Model) privateOperation() bool {
	return m.mcpWizard != nil || m.mcpOAuth != nil || m.larkWizard != nil || m.docxWizard != nil ||
		m.providerKey != nil || m.mcpRemoval != nil || m.larkUpdate != nil || m.extensionSetupText != ""
}

// armScheduleWake re-arms the session timer when the model has just returned to
// idle. It is a no-op while a run or session operation is in flight, so the
// settle pull and the timer never race for the same reminder.
func (m Model) armScheduleWake() {
	if m.session == nil || m.session.wake == nil {
		return
	}
	// The same gate the wake itself uses. Waiting on a trust question or an
	// operator-only wizard must not spin a 1ms timer on an already-due reminder;
	// every such surface closes through an Update, which re-arms right after.
	if !m.canStartScheduledRun() {
		return
	}
	m.session.wake.Arm()
}

// rearmScheduleWakeAfter is the single place that decides when a timer must be
// armed again: every message that can leave the model idle goes through here,
// so a new settle exit cannot forget it. A wake is deliberately absent: that
// path decides for itself whether arming is safe (see handleScheduleWake).
func (m Model) rearmScheduleWakeAfter(msg tea.Msg) {
	if _, isWake := msg.(scheduleWakeMsg); isWake {
		// handleScheduleWake decided this on its own; a second arm here would
		// point the timer at the same due instant and spin.
		return
	}
	// Not an enumeration of "settle" messages: any message at all may be the
	// last one before idle (a wizard closing, a clock, a reminder created while
	// idle). Whenever the session is idle and a reminder exists, the timer is
	// recomputed from NextFire; re-arming an already-armed timer is harmless
	// and keeps a newly created or earlier reminder from waiting for a run end.
	m.armScheduleWake()
}
