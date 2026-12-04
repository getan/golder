package appsession

import (
	"fmt"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

// workedForText returns the completed-turn footer: Codex's "Worked for" duration
// plus the local wall-clock completion time. Only a turn that did concrete work
// and ran for more than a minute gets one; pure conversation and short work stay
// quiet.
func workedForText(worked bool, started, now time.Time) string {
	if !worked || started.IsZero() {
		return ""
	}
	elapsed := now.Sub(started)
	if elapsed <= time.Minute {
		return ""
	}
	return "Worked for " + formatWorkedDuration(elapsed) + " · " + completionStamp(started, now)
}

// completionStamp keeps the footer compact for same-day turns, but adds the
// date when the turn crossed midnight (and the year when it crossed New Year).
func completionStamp(started, now time.Time) string {
	startYear, startMonth, startDay := started.Date()
	nowYear, nowMonth, nowDay := now.Date()
	switch {
	case startYear != nowYear:
		return now.Format("2006-01-02 15:04")
	case startMonth != nowMonth || startDay != nowDay:
		return now.Format("01-02 15:04")
	default:
		return now.Format("15:04")
	}
}

// recordedWorkedForText rebuilds the footer from a resumed assistant message.
// Older sessions carry zero values and therefore stay footer-free.
func recordedWorkedForText(msg agentcore.AssistantMessage) string {
	if !msg.TurnHadWork || msg.TurnDurationMS <= 0 || msg.TurnCompletedAt <= 0 {
		return ""
	}
	completed := time.UnixMilli(msg.TurnCompletedAt)
	duration := time.Duration(msg.TurnDurationMS) * time.Millisecond
	return workedForText(true, completed.Add(-duration), completed)
}

// stampTurnFooter writes the footer metadata onto the last assistant message so
// the session entry can carry it across resume. The caller has already checked
// that the run did concrete work.
func stampTurnFooter(msgs agentcore.MessageList, completedAt time.Time, duration time.Duration) (agentcore.AssistantMessage, bool) {
	if duration <= 0 {
		return agentcore.AssistantMessage{}, false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(agentcore.AssistantMessage)
		if !ok {
			continue
		}
		msg.TurnDurationMS = duration.Milliseconds()
		msg.TurnHadWork = true
		msg.TurnCompletedAt = completedAt.UnixMilli()
		msgs[i] = msg
		return msg, true
	}
	return agentcore.AssistantMessage{}, false
}

// updateTurnFooter rewrites the last persisted assistant entry with the
// completed-turn stats. The final assistant is often checkpointed before run
// end, so appending alone cannot carry the footer into a resumed session.
func (c *Controller) updateTurnFooter(msg agentcore.AssistantMessage) {
	c.mu.Lock()
	store, id, leaf, readOnly := c.store, c.header.ID, c.curLeaf, c.readOnly
	c.mu.Unlock()
	if store == nil || readOnly || id == "" || leaf == "" {
		return
	}
	_ = store.UpdateLastAssistant(id, leaf, msg)
}

// formatWorkedDuration matches Codex's compact duration: 42s, 1m 05s,
// 1h 02m 03s.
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
