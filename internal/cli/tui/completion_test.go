package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
)

func newWorkedModel(t *testing.T) Model {
	t.Helper()
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.beginRun(nil)
	return m
}

func finalAnswerMsg(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func TestRunEndAddsWorkedForAfterLongWorkTurn(t *testing.T) {
	m := newWorkedModel(t)
	m.transcript.addUser("long task")
	m.transcript.finalizeTurn(finalAnswerMsg("the answer"))
	m.spinner.start = time.Now().Add(-2 * time.Minute)
	m.runHadWork = true

	m = apply(t, m, runEndMsg{})
	last := m.transcript.blocks[len(m.transcript.blocks)-1]
	if last.role != roleMeta || !strings.HasPrefix(last.text, "Worked for 2m") || !strings.Contains(last.text, " · ") {
		t.Fatalf("last block = %+v, want a Worked for footer", last)
	}
	if !strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "the answer") {
		t.Fatal("footer replaced the final answer")
	}
}

func TestRunEndOmitsWorkedForForShortOrNonWorkTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worked bool
		start  time.Time
	}{
		{name: "short work", worked: true, start: time.Now()},
		{name: "long chat", worked: false, start: time.Now().Add(-2 * time.Minute)},
		{name: "short chat", worked: false, start: time.Now()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newWorkedModel(t)
			m.spinner.start = tc.start
			m.runHadWork = tc.worked
			m = apply(t, m, runEndMsg{})
			if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "Worked for") {
				t.Fatal("short or non-work turn grew a Worked for footer")
			}
		})
	}
}

func TestRunEndSkipsWorkedForOnFailureInterruptAndSideRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  runEndMsg
		side bool
	}{
		{name: "error", msg: runEndMsg{err: errors.New("boom")}},
		{name: "interrupt", msg: runEndMsg{err: context.Canceled}},
		{name: "side thread", msg: runEndMsg{}, side: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newWorkedModel(t)
			m.spinner.start = time.Now().Add(-2 * time.Minute)
			m.runHadWork = true
			m.sideRun = tc.side
			m = apply(t, m, tc.msg)
			if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "Worked for") {
				t.Fatal("failed, interrupted or side run claimed work completion")
			}
		})
	}
}

func TestIntermediateTurnDoesNotAddWorkedFor(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, turnEndMsg{msg: finalAnswerMsg("an intermediate step")})
	if strings.Contains(strings.Join(blockTexts(m.transcript), "\n"), "Worked for") {
		t.Fatal("intermediate turn was marked as a completed task")
	}
}

func TestWorkedForText(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		worked  bool
		started time.Time
		want    string
	}{
		{name: "short", worked: true, started: now.Add(-12 * time.Second)},
		{name: "exactly one minute", worked: true, started: now.Add(-time.Minute)},
		{name: "one second over", worked: true, started: now.Add(-61 * time.Second), want: "Worked for 1m 01s · 12:00"},
		{name: "hours", worked: true, started: now.Add(-(2*time.Hour + 3*time.Minute + 4*time.Second)), want: "Worked for 2h 03m 04s · 12:00"},
		{name: "chat", worked: false, started: now.Add(-2 * time.Minute)},
		{name: "no start", worked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workedForText(tc.worked, tc.started, now); got != tc.want {
				t.Fatalf("workedForText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCompletionStamp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		started time.Time
		now     time.Time
		want    string
	}{
		{name: "same day", started: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC), now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC), want: "12:00"},
		{name: "crosses midnight", started: time.Date(2026, 12, 4, 23, 0, 0, 0, time.UTC), now: time.Date(2026, 12, 5, 0, 5, 0, 0, time.UTC), want: "12-05 00:05"},
		{name: "crosses year", started: time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC), now: time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC), want: "2027-01-01 00:05"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := completionStamp(tc.started, tc.now); got != tc.want {
				t.Fatalf("completionStamp = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSeedTranscriptReplaysWorkedForFooter(t *testing.T) {
	completed := time.Now()
	history := []agentcore.Message{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("task")}},
		agentcore.AssistantMessage{
			RoleField:       agentcore.RoleAssistant,
			Content:         agentcore.ContentList{agentcore.NewTextContent("done")},
			TurnDurationMS:  (2 * time.Minute).Milliseconds(),
			TurnHadWork:     true,
			TurnCompletedAt: completed.UnixMilli(),
		},
	}
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	seedTranscript(&m.transcript, history)
	last := m.transcript.blocks[len(m.transcript.blocks)-1]
	if last.role != roleMeta || !strings.HasPrefix(last.text, "Worked for 2m") {
		t.Fatalf("last block = %+v, want the replayed Worked for footer", last)
	}
}
