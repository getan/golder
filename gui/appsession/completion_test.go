package appsession

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestShortSuccessfulRunAddsDurationMeta(t *testing.T) {
	c, p := newSteeringController(t)
	if err := c.Submit(context.Background(), "initial"); err != nil {
		t.Fatal(err)
	}
	if got := waitSteeringRequest(t, p); strings.Join(got, "|") != "user:initial" {
		t.Fatalf("initial request = %v", got)
	}
	close(p.releases[0])
	waitSteeringEvent(t, c, EventRunEnd, "")

	var found bool
	for _, item := range c.Snapshot().Items {
		if item.Kind == ItemMeta && strings.HasPrefix(item.Text, "0s") {
			found = true
		}
	}
	if !found {
		t.Fatalf("short conversation did not get duration metadata: %+v", c.Snapshot().Items)
	}
}

func TestLongWorkedRunAddsCompletionMeta(t *testing.T) {
	c, p := newSteeringController(t)
	if err := c.Submit(context.Background(), "initial"); err != nil {
		t.Fatal(err)
	}
	if got := waitSteeringRequest(t, p); strings.Join(got, "|") != "user:initial" {
		t.Fatalf("initial request = %v", got)
	}
	c.mu.Lock()
	c.runStartedAt = time.Now().Add(-2 * time.Minute)
	c.runHadWork = true
	c.mu.Unlock()
	close(p.releases[0])
	waitSteeringEvent(t, c, EventRunEnd, "")

	var found bool
	for _, item := range c.Snapshot().Items {
		if item.Kind == ItemMeta && strings.HasPrefix(item.Text, "Worked for 2m") && strings.Contains(item.Text, " · ") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("long work completion metadata missing from %+v", c.Snapshot().Items)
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

func TestSeedReplaysWorkedForFooter(t *testing.T) {
	c, _ := newSteeringController(t)
	completed := time.Now()
	c.seed([]agentcore.Message{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("task")}},
		agentcore.AssistantMessage{
			RoleField:       agentcore.RoleAssistant,
			Content:         agentcore.ContentList{agentcore.NewTextContent("done")},
			TurnDurationMS:  (2 * time.Minute).Milliseconds(),
			TurnHadWork:     true,
			TurnCompletedAt: completed.UnixMilli(),
		},
	})
	var found bool
	for _, item := range c.Snapshot().Items {
		if item.Kind == ItemMeta && strings.HasPrefix(item.Text, "Worked for 2m") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("replayed completion metadata missing from %+v", c.Snapshot().Items)
	}
}
