package tui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
)

// runTokenUsage is the run-wide token accounting accumulated across every
// assistant response in one run. InputTokens is normalized to include cache
// reads and writes, with the cached components broken out separately.
type runTokenUsage struct {
	InputTokens         int
	UncachedInputTokens int
	OutputTokens        int
	CacheReadTokens     int
	CacheWriteTokens    int
	CacheReported       bool
}

// add folds one assistant response's usage into the run totals. Provider
// cache conventions differ: Anthropic reports uncached input in InputTokens
// plus separate cache-read/cache-write fields, while OpenAI- and Gemini-wire
// responses include cached tokens inside InputTokens via IncludedCacheTokens.
func (u *runTokenUsage) add(usage *agentcore.Usage) {
	if u == nil || usage == nil {
		return
	}
	if usage.CacheReadTokens != 0 || usage.CacheWriteTokens != 0 {
		u.InputTokens += usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
		u.UncachedInputTokens += usage.InputTokens
		u.CacheReadTokens += usage.CacheReadTokens
		u.CacheWriteTokens += usage.CacheWriteTokens
		u.OutputTokens += usage.OutputTokens
		u.CacheReported = u.CacheReported || usage.CacheReported ||
			usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0
		return
	}
	total := usage.InputTokens
	cached := usage.IncludedCacheTokens
	if cached < 0 {
		cached = 0
	}
	if cached > total {
		cached = total
	}
	u.InputTokens += total
	u.UncachedInputTokens += total - cached
	u.CacheReadTokens += cached
	u.OutputTokens += usage.OutputTokens
	u.CacheReported = u.CacheReported || usage.CacheReported
}

func (u runTokenUsage) cacheHitPercent() (float64, bool) {
	if !u.CacheReported || u.InputTokens <= 0 {
		return 0, false
	}
	pct := float64(u.CacheReadTokens) / float64(u.InputTokens) * 100
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return pct, true
}

// costUSD estimates this run's API-equivalent cost from models.dev's
// per-million-token prices. Missing cache rates fall back to the input rate.
func (u runTokenUsage) costUSD(cost provider.ModelCost) float64 {
	const perMillion = 1_000_000.0
	cacheRead := cost.CacheRead
	if cacheRead <= 0 {
		cacheRead = cost.Input
	}
	cacheWrite := cost.CacheWrite
	if cacheWrite <= 0 {
		cacheWrite = cost.Input
	}
	return (float64(u.UncachedInputTokens)*cost.Input +
		float64(u.CacheReadTokens)*cacheRead +
		float64(u.CacheWriteTokens)*cacheWrite +
		float64(u.OutputTokens)*cost.Output) / perMillion
}

func runStatsText(usage runTokenUsage, generation time.Duration, costUSD float64, costKnown bool) string {
	parts := make([]string, 0, 4)
	if generation > 0 && usage.OutputTokens > 0 {
		tps := float64(usage.OutputTokens) / generation.Seconds()
		if !math.IsNaN(tps) && !math.IsInf(tps, 0) {
			parts = append(parts, fmt.Sprintf("%.1f tps", tps))
		}
	}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 {
		parts = append(parts, "↑"+compactTokenCount(usage.InputTokens)+" ↓"+compactTokenCount(usage.OutputTokens))
	}
	if pct, ok := usage.cacheHitPercent(); ok {
		parts = append(parts, fmt.Sprintf("cache hit %.0f%%", pct))
	}
	if costKnown && (usage.InputTokens > 0 || usage.OutputTokens > 0) {
		parts = append(parts, fmt.Sprintf("≈$%.4f at API rates", costUSD))
	}
	return strings.Join(parts, " · ")
}

func compactTokenCount(n int) string {
	if n < 0 {
		n = 0
	}
	if n >= 1_000_000 {
		return trimZeroDecimal(fmt.Sprintf("%.1f", float64(n)/1_000_000)) + "M"
	}
	if n >= 1_000 {
		return trimZeroDecimal(fmt.Sprintf("%.1f", float64(n)/1_000)) + "k"
	}
	return fmt.Sprintf("%d", n)
}

func trimZeroDecimal(s string) string {
	return strings.TrimSuffix(s, ".0")
}

// completedRunFooter builds the successful-run meta line: the existing
// Worked-for footer for long tool-using turns, extended with token/cache/cost
// accounting, or a compact duration-led summary for shorter completed runs.
func completedRunFooter(worked bool, started, completed time.Time, usage runTokenUsage, generation time.Duration, costUSD float64, costKnown bool) string {
	workedLine := workedForText(worked, started, completed)
	stats := runStatsText(usage, generation, costUSD, costKnown)
	if workedLine != "" {
		if stats != "" {
			return workedLine + " · " + stats
		}
		return workedLine
	}
	if started.IsZero() {
		return ""
	}
	elapsed := completed.Sub(started)
	if elapsed < 0 {
		elapsed = 0
	}
	if stats == "" {
		return formatElapsed(elapsed)
	}
	return formatElapsed(elapsed) + " · " + stats
}

func newTurnStats(duration, generation time.Duration, usage runTokenUsage, costUSD float64, costKnown bool) *agentcore.TurnStats {
	return &agentcore.TurnStats{
		DurationMS:          duration.Milliseconds(),
		GenerationMS:        generation.Milliseconds(),
		InputTokens:         usage.InputTokens,
		UncachedInputTokens: usage.UncachedInputTokens,
		OutputTokens:        usage.OutputTokens,
		CacheReadTokens:     usage.CacheReadTokens,
		CacheWriteTokens:    usage.CacheWriteTokens,
		CacheReported:       usage.CacheReported,
		CostUSD:             costUSD,
		CostKnown:           costKnown,
	}
}

func (m Model) runModelCost() (provider.ModelCost, bool) {
	providerName, model := m.opts.ProviderName, m.opts.Model
	if m.live != nil {
		if m.live.ProviderName != "" {
			providerName = m.live.ProviderName
		}
		if m.live.Model != "" {
			model = m.live.Model
		}
	}
	return provider.ModelCostFor(providerName, model)
}

// stampTurnStats attaches the completed-run accounting to the last assistant
// message so session replay can redraw the footer after resume.
func stampTurnStats(msgs agentcore.MessageList, stats *agentcore.TurnStats) (agentcore.AssistantMessage, bool) {
	if stats == nil {
		return agentcore.AssistantMessage{}, false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(agentcore.AssistantMessage)
		if !ok {
			continue
		}
		msg.TurnStats = stats
		msgs[i] = msg
		return msg, true
	}
	return agentcore.AssistantMessage{}, false
}

// recordedTurnFooter restores the completed-run meta line from a persisted
// assistant message. Older sessions only carry the Worked-for fields; newer
// ones also carry TurnStats.
func recordedTurnFooter(msg agentcore.AssistantMessage) string {
	worked := recordedWorkedForText(msg)
	stats := ""
	var elapsed time.Duration
	if ts := msg.TurnStats; ts != nil {
		usage := runTokenUsage{
			InputTokens:         ts.InputTokens,
			UncachedInputTokens: ts.UncachedInputTokens,
			OutputTokens:        ts.OutputTokens,
			CacheReadTokens:     ts.CacheReadTokens,
			CacheWriteTokens:    ts.CacheWriteTokens,
			CacheReported:       ts.CacheReported,
		}
		stats = runStatsText(usage, time.Duration(ts.GenerationMS)*time.Millisecond, ts.CostUSD, ts.CostKnown)
		elapsed = time.Duration(ts.DurationMS) * time.Millisecond
	}
	if worked != "" {
		if stats != "" {
			return worked + " · " + stats
		}
		return worked
	}
	if msg.TurnStats == nil || msg.TurnStats.DurationMS <= 0 {
		return ""
	}
	if stats == "" {
		return formatElapsed(elapsed)
	}
	return formatElapsed(elapsed) + " · " + stats
}
