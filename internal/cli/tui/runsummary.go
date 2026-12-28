package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runsummary"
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
	if u == nil {
		return
	}
	shared := runsummary.Usage(*u)
	shared.Add(usage)
	*u = runTokenUsage(shared)
}

func (u runTokenUsage) cacheHitPercent() (float64, bool) {
	return runsummary.Usage(u).CacheHitPercent()
}

// costUSD estimates this run's API-equivalent cost from models.dev's
// per-million-token prices. Missing cache rates fall back to the input rate.
func (u runTokenUsage) costUSD(cost provider.ModelCost) float64 {
	return runsummary.Usage(u).CostUSD(cost)
}

func runStatsText(usage runTokenUsage, generation time.Duration, costUSD float64, costKnown bool) string {
	return runsummary.StatsText(runsummary.Usage(usage), generation, costUSD, costKnown)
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
	return runsummary.CompletedFooter(worked, started, completed, runsummary.Usage(usage), generation, costUSD, costKnown)
}

func newTurnStats(duration, generation time.Duration, usage runTokenUsage, costUSD float64, costKnown bool) *agentcore.TurnStats {
	return runsummary.NewTurnStats(duration, generation, runsummary.Usage(usage), costUSD, costKnown)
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
	return runsummary.StampTurnStats(msgs, stats)
}

// recordedTurnFooter restores the completed-run meta line from a persisted
// assistant message. Older sessions only carry the Worked-for fields; newer
// ones also carry TurnStats.
func recordedTurnFooter(msg agentcore.AssistantMessage) string {
	return runsummary.RecordedFooter(msg)
}
