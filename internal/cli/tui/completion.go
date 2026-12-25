package tui

import (
	"fmt"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runsummary"
)

// workedForText returns the completed-turn footer: Codex's "Worked for" duration
// plus the local wall-clock completion time. It is only printed for a turn that
// performed concrete work and ran for more than a minute; pure conversation and
// short work stay quiet.
func workedForText(worked bool, started, now time.Time) string {
	return runsummary.WorkedForText(worked, started, now)
}

// completionStamp keeps the footer compact for same-day turns, but adds the
// date when the turn crossed midnight (and the year when it crossed New Year).
func completionStamp(started, now time.Time) string {
	return runsummary.CompletionStamp(started, now)
}

// recordedWorkedForText rebuilds the footer from a resumed assistant message.
// Older sessions carry zero values and therefore stay footer-free.
func recordedWorkedForText(msg agentcore.AssistantMessage) string {
	return runsummary.RecordedFooter(msg)
}

// stampTurnFooter writes the footer metadata onto the last assistant message so
// the session entry can carry it across resume. The caller has already checked
// that the run did concrete work.
func stampTurnFooter(msgs agentcore.MessageList, completedAt time.Time, duration time.Duration) (agentcore.AssistantMessage, bool) {
	return runsummary.StampWorkedFor(msgs, completedAt, duration)
}

// formatWorkedDuration matches Codex's compact duration: 42s, 1m 05s,
// 1h 02m 03s. Only the whole-second part is shown.
func formatWorkedDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm %02ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh %02dm %02ds", secs/3600, (secs%3600)/60, secs%60)
}
