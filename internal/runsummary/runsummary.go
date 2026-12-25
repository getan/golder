// Package runsummary formats the completed-turn footer shared by the TUI and
// native GUI. Keeping the accounting and wording here prevents frontends from
// drifting into different duration/token/cache/cost summaries.
package runsummary

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
)

type Usage struct {
	InputTokens         int
	UncachedInputTokens int
	OutputTokens        int
	CacheReadTokens     int
	CacheWriteTokens    int
	CacheReported       bool
}

func (u *Usage) Add(usage *agentcore.Usage) {
	if u == nil || usage == nil {
		return
	}
	if usage.CacheReadTokens != 0 || usage.CacheWriteTokens != 0 {
		u.InputTokens += usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
		u.UncachedInputTokens += usage.InputTokens
		u.CacheReadTokens += usage.CacheReadTokens
		u.CacheWriteTokens += usage.CacheWriteTokens
		u.OutputTokens += usage.OutputTokens
		u.CacheReported = u.CacheReported || usage.CacheReported || usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0
		return
	}
	total := usage.InputTokens
	cached := max(0, min(usage.IncludedCacheTokens, total))
	u.InputTokens += total
	u.UncachedInputTokens += total - cached
	u.CacheReadTokens += cached
	u.OutputTokens += usage.OutputTokens
	u.CacheReported = u.CacheReported || usage.CacheReported
}

func (u Usage) CacheHitPercent() (float64, bool) {
	if !u.CacheReported || u.InputTokens <= 0 {
		return 0, false
	}
	pct := float64(u.CacheReadTokens) / float64(u.InputTokens) * 100
	return max(0, min(pct, 100)), true
}

func (u Usage) CostUSD(cost provider.ModelCost) float64 {
	const perMillion = 1_000_000.0
	cacheRead, cacheWrite := cost.CacheRead, cost.CacheWrite
	if cacheRead <= 0 {
		cacheRead = cost.Input
	}
	if cacheWrite <= 0 {
		cacheWrite = cost.Input
	}
	return (float64(u.UncachedInputTokens)*cost.Input +
		float64(u.CacheReadTokens)*cacheRead +
		float64(u.CacheWriteTokens)*cacheWrite +
		float64(u.OutputTokens)*cost.Output) / perMillion
}

func StatsText(usage Usage, generation time.Duration, costUSD float64, costKnown bool) string {
	parts := make([]string, 0, 4)
	if generation > 0 && usage.OutputTokens > 0 {
		tps := float64(usage.OutputTokens) / generation.Seconds()
		if !math.IsNaN(tps) && !math.IsInf(tps, 0) {
			parts = append(parts, fmt.Sprintf("%.1f tps", tps))
		}
	}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 {
		parts = append(parts, "↑"+CompactTokenCount(usage.InputTokens)+" ↓"+CompactTokenCount(usage.OutputTokens))
	}
	if pct, ok := usage.CacheHitPercent(); ok {
		parts = append(parts, fmt.Sprintf("cache hit %.0f%%", pct))
	}
	if costKnown && (usage.InputTokens > 0 || usage.OutputTokens > 0) {
		parts = append(parts, fmt.Sprintf("≈$%.4f at API rates", costUSD))
	}
	return strings.Join(parts, " · ")
}

func WorkedForText(worked bool, started, now time.Time) string {
	if !worked || started.IsZero() || now.Sub(started) <= time.Minute {
		return ""
	}
	return "Worked for " + formatWorkedDuration(now.Sub(started)) + " · " + CompletionStamp(started, now)
}

func CompletedFooter(worked bool, started, completed time.Time, usage Usage, generation time.Duration, costUSD float64, costKnown bool) string {
	workedLine := WorkedForText(worked, started, completed)
	stats := StatsText(usage, generation, costUSD, costKnown)
	if workedLine != "" {
		if stats != "" {
			return workedLine + " · " + stats
		}
		return workedLine
	}
	if started.IsZero() {
		return ""
	}
	return FormatElapsed(max(completed.Sub(started), 0)) + optionalStats(stats)
}

func NewTurnStats(duration, generation time.Duration, usage Usage, costUSD float64, costKnown bool) *agentcore.TurnStats {
	return &agentcore.TurnStats{DurationMS: duration.Milliseconds(), GenerationMS: generation.Milliseconds(), InputTokens: usage.InputTokens, UncachedInputTokens: usage.UncachedInputTokens, OutputTokens: usage.OutputTokens, CacheReadTokens: usage.CacheReadTokens, CacheWriteTokens: usage.CacheWriteTokens, CacheReported: usage.CacheReported, CostUSD: costUSD, CostKnown: costKnown}
}

func StampTurnStats(msgs agentcore.MessageList, stats *agentcore.TurnStats) (agentcore.AssistantMessage, bool) {
	if stats == nil {
		return agentcore.AssistantMessage{}, false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(agentcore.AssistantMessage)
		if ok {
			msg.TurnStats = stats
			msgs[i] = msg
			return msg, true
		}
	}
	return agentcore.AssistantMessage{}, false
}

func StampWorkedFor(msgs agentcore.MessageList, completedAt time.Time, duration time.Duration) (agentcore.AssistantMessage, bool) {
	if duration <= 0 {
		return agentcore.AssistantMessage{}, false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(agentcore.AssistantMessage)
		if ok {
			msg.TurnDurationMS, msg.TurnHadWork, msg.TurnCompletedAt = duration.Milliseconds(), true, completedAt.UnixMilli()
			msgs[i] = msg
			return msg, true
		}
	}
	return agentcore.AssistantMessage{}, false
}

func RecordedFooter(msg agentcore.AssistantMessage) string {
	var usage Usage
	var generation, elapsed time.Duration
	var cost float64
	var costKnown bool
	if stats := msg.TurnStats; stats != nil {
		usage = Usage{InputTokens: stats.InputTokens, UncachedInputTokens: stats.UncachedInputTokens, OutputTokens: stats.OutputTokens, CacheReadTokens: stats.CacheReadTokens, CacheWriteTokens: stats.CacheWriteTokens, CacheReported: stats.CacheReported}
		generation, elapsed, cost, costKnown = time.Duration(stats.GenerationMS)*time.Millisecond, time.Duration(stats.DurationMS)*time.Millisecond, stats.CostUSD, stats.CostKnown
	}
	if msg.TurnHadWork && msg.TurnDurationMS > 0 {
		completed := time.UnixMilli(msg.TurnCompletedAt)
		started := completed.Add(-time.Duration(msg.TurnDurationMS) * time.Millisecond)
		return CompletedFooter(true, started, completed, usage, generation, cost, costKnown)
	}
	if elapsed > 0 {
		return FormatElapsed(elapsed) + optionalStats(StatsText(usage, generation, cost, costKnown))
	}
	return ""
}

func CompactTokenCount(n int) string {
	if n < 0 {
		n = 0
	}
	if n >= 1_000_000 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000_000), ".0") + "M"
	}
	if n >= 1_000 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000), ".0") + "k"
	}
	return fmt.Sprintf("%d", n)
}

func CompletionStamp(started, now time.Time) string {
	sy, sm, sd := started.Date()
	ny, nm, nd := now.Date()
	switch {
	case sy != ny:
		return now.Format("2006-01-02 15:04")
	case sm != nm || sd != nd:
		return now.Format("01-02 15:04")
	default:
		return now.Format("15:04")
	}
}

func FormatElapsed(d time.Duration) string {
	secs := int(max(d, 0) / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	secs %= 60
	if mins < 60 {
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%dh %dm", mins/60, mins%60)
}

func formatWorkedDuration(d time.Duration) string {
	secs := int(max(d, 0) / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm %02ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh %02dm %02ds", secs/3600, (secs%3600)/60, secs%60)
}

func optionalStats(stats string) string {
	if stats == "" {
		return ""
	}
	return " · " + stats
}
