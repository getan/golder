package tui

import (
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

// TestScheduleWakeDeliversWhileIdle pins the 2026-12-11 failure: sched-1 came
// due at 08:15Z while the TUI was idle and only surfaced when the operator
// typed at 08:31Z. The timer must deliver without a run or a keystroke.
func TestScheduleWakeDeliversWhileIdle(t *testing.T) {
	sched := agenttool.NewSchedule()
	// Wall clock on purpose: the timer runs in real time, so pinning the
	// scheduler clock would make TakeDue disagree with the timer that fired.
	at := time.Now().Add(20 * time.Millisecond)
	if _, err := sched.Create("check the close", &at, 0); err != nil {
		t.Fatalf("create: %v", err)
	}

	started := make(chan string, 1)
	m := NewModel(Options{NoAnimations: true, NoPromptTemplates: true})
	wake := newScheduleWake(sched)
	m.session = &runSession{schedule: sched, wake: wake}
	m.startRunFn = func(prompt string, _ *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		started <- prompt
		return newEventChan(), nil
	}
	// Deliver exactly as Run does: through Program.Send, into Update. The wake
	// must start a turn by itself, with no keystroke and no run in flight.
	wake.bind(func(msg tea.Msg) {
		next, _ := m.Update(msg)
		m = next.(Model)
	})
	wake.Arm()
	defer wake.Close()

	select {
	case prompt := <-started:
		if prompt != "check the close" {
			t.Fatalf("started %q, want the reminder prompt", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an idle session never delivered the due reminder")
	}
	// TakeDue consumed the one-shot, so nothing is left to wake for.
	if next, ok := sched.NextFire(); ok {
		t.Fatalf("delivered one-shot still fires at %v", next)
	}
}

// TestScheduleWakeTakesDueOnce pins that the timer path and the settle pull
// share TakeDue: a reminder delivered by the timer is not delivered again by
// the follow-up seam.
func TestScheduleWakeTakesDueOnce(t *testing.T) {
	now := time.Now()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := sched.Create("overdue", &at, 0); err != nil {
		t.Fatalf("create: %v", err)
	}

	m := NewModel(Options{NoAnimations: true, NoPromptTemplates: true})
	m.session = &runSession{schedule: sched}

	first := m.takeDueScheduled()
	second := m.takeDueScheduled()
	if len(first) != 1 || first[0] != "overdue" {
		t.Fatalf("first take = %v, want [overdue]", first)
	}
	if len(second) != 0 {
		t.Fatalf("second take = %v, want none", second)
	}
}

// TestScheduleWakeCloseStopsDelivery pins that a closed session cannot wake the
// tea loop after teardown.
func TestScheduleWakeCloseStopsDelivery(t *testing.T) {
	now := time.Now()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	at := now.Add(20 * time.Millisecond)
	if _, err := sched.Create("late", &at, 0); err != nil {
		t.Fatalf("create: %v", err)
	}

	var sent atomic.Int32
	wake := newScheduleWake(sched)
	wake.bind(func(tea.Msg) { sent.Add(1) })
	wake.Arm()
	wake.Close()
	time.Sleep(80 * time.Millisecond)

	if got := sent.Load(); got != 0 {
		t.Fatalf("closed wake delivered %d times, want 0", got)
	}
}

// A reminder that comes due while an operator-only surface is open must stay
// pending, not be consumed or replaced: the trust question / wizard still owns
// the keyboard, and the reminder is delivered after it closes.
func TestScheduleWakeWaitsForOperatorSurface(t *testing.T) {
	now := time.Now()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := sched.Create("after the wizard", &at, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	wake := newScheduleWake(sched)
	m := NewModel(Options{NoAnimations: true, NoPromptTemplates: true})
	m.session = &runSession{schedule: sched, wake: wake}
	var started bool
	m.startRunFn = func(string, *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		started = true
		return newEventChan(), nil
	}
	for name, block := range map[string]func(*Model){
		"trust":      func(m *Model) { m.pendingTrust = true },
		"approval":   func(m *Model) { m.approval.active = true },
		"mcp wizard": func(m *Model) { m.mcpWizard = &mcpAddWizard{} },
		"remote":     func(m *Model) { m.remoteStarting = true },
	} {
		block(&m)
		next, _ := m.handleScheduleWake()
		m = next.(Model)
		if started {
			t.Fatalf("%s: reminder started a run behind an operator surface", name)
		}
		if got := sched.TakeDue(now); len(got) != 1 {
			t.Fatalf("%s: reminder was consumed while blocked (TakeDue = %v)", name, got)
		}
		// Put it back for the next surface: this test is about consumption, and
		// a one-shot marked delivered by the probe above would hide the bug.
		again := at
		if _, err := sched.Create("after the wizard", &again, 0); err != nil {
			t.Fatalf("%s: recreate: %v", name, err)
		}
		m = NewModel(Options{NoAnimations: true, NoPromptTemplates: true})
		m.session = &runSession{schedule: sched, wake: wake}
		m.startRunFn = func(string, *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
			started = true
			return newEventChan(), nil
		}
	}
}

// With an idle session, a reminder created outside a run (a slash command, an
// SDK client) must arm the timer on the next Update without waiting for a run
// to end or the user to type.
func TestScheduleWakeArmsForReminderCreatedWhileIdle(t *testing.T) {
	now := time.Now()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	wake := newScheduleWake(sched)
	m := NewModel(Options{NoAnimations: true, NoPromptTemplates: true})
	m.session = &runSession{schedule: sched, wake: wake}
	at := now.Add(time.Hour)
	if _, err := sched.Create("later", &at, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Any message at all is an idle surface; the timer is re-armed after it.
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	m = next.(Model)
	if _, ok := sched.NextFire(); !ok {
		t.Fatal("reminder disappeared from the scheduler")
	}
	if got := m.session.wake; got == nil {
		t.Fatal("session lost its wake timer")
	}
	wake.mu.Lock()
	armed := wake.timer != nil
	wake.mu.Unlock()
	if !armed {
		t.Fatal("an idle Update did not arm the timer for the new reminder")
	}
	defer wake.Close()
}
