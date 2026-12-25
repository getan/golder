package appsession

import (
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runsummary"
)

// workedForText returns the completed-turn footer: Codex's "Worked for" duration
// plus the local wall-clock completion time. Only a turn that did concrete work
// and ran for more than a minute gets one; pure conversation and short work stay
// quiet.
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
