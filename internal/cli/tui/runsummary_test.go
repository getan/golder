package tui

import (
	"math"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
)

func TestRunTokenUsageNormalizesProviderCacheConventions(t *testing.T) {
	var exclusive runTokenUsage
	exclusive.add(&agentcore.Usage{
		InputTokens:      100,
		OutputTokens:     50,
		CacheReadTokens:  900,
		CacheWriteTokens: 200,
		CacheReported:    true,
	})
	if exclusive.InputTokens != 1200 || exclusive.UncachedInputTokens != 100 ||
		exclusive.CacheReadTokens != 900 || exclusive.CacheWriteTokens != 200 ||
		exclusive.OutputTokens != 50 || !exclusive.CacheReported {
		t.Fatalf("exclusive usage = %+v, want total input 1200 and cached components preserved", exclusive)
	}
	if pct, ok := exclusive.cacheHitPercent(); !ok || math.Abs(pct-75) > 0.001 {
		t.Fatalf("exclusive cache hit = %v ok=%t, want 75%%", pct, ok)
	}
	cost := exclusive.costUSD(provider.ModelCost{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75})
	wantCost := (100*3.0 + 900*0.3 + 200*3.75 + 50*15.0) / 1_000_000.0
	if math.Abs(cost-wantCost) > 1e-12 {
		t.Fatalf("exclusive cost = %v, want %v", cost, wantCost)
	}

	var inclusive runTokenUsage
	inclusive.add(&agentcore.Usage{
		InputTokens:         1000,
		OutputTokens:        100,
		IncludedCacheTokens: 800,
		CacheReported:       true,
	})
	if inclusive.InputTokens != 1000 || inclusive.UncachedInputTokens != 200 ||
		inclusive.CacheReadTokens != 800 || inclusive.CacheWriteTokens != 0 ||
		inclusive.OutputTokens != 100 {
		t.Fatalf("inclusive usage = %+v, want total input 1000/uncached 200/cache read 800", inclusive)
	}
	if pct, ok := inclusive.cacheHitPercent(); !ok || math.Abs(pct-80) > 0.001 {
		t.Fatalf("inclusive cache hit = %v ok=%t, want 80%%", pct, ok)
	}

	var unreported runTokenUsage
	unreported.add(&agentcore.Usage{InputTokens: 500, OutputTokens: 20})
	if _, ok := unreported.cacheHitPercent(); ok {
		t.Fatal("cache hit reported for a provider without cache telemetry")
	}
	if text := runStatsText(unreported, time.Second, 0, false); strings.Contains(text, "cache hit") {
		t.Fatalf("unreported cache leaked into summary: %q", text)
	}
}

func TestRunStatsTextAndCompletedFooter(t *testing.T) {
	usage := runTokenUsage{
		InputTokens:         115000,
		UncachedInputTokens: 18400,
		OutputTokens:        172,
		CacheReadTokens:     96600,
		CacheReported:       true,
	}
	stats := runStatsText(usage, 1584*time.Millisecond, 0.0098, true)
	for _, want := range []string{"108.6 tps", "↑115k ↓172", "cache hit 84%", "≈$0.0098 at API rates"} {
		if !strings.Contains(stats, want) {
			t.Fatalf("runStatsText = %q, missing %q", stats, want)
		}
	}
	started := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	completed := started.Add(13 * time.Second)
	if got := completedRunFooter(false, started, completed, usage, 1584*time.Millisecond, 0.0098, true); !strings.HasPrefix(got, "13s · ") {
		t.Fatalf("short completed footer = %q, want duration-led summary", got)
	}
	long := completedRunFooter(true, started, started.Add(2*time.Minute), runTokenUsage{}, 0, 0, false)
	if !strings.HasPrefix(long, "Worked for 2m 00s · ") {
		t.Fatalf("long worked footer = %q, want preserved Worked for prefix", long)
	}
}

func TestRunEndShowsUsageSummaryAndReplay(t *testing.T) {
	m := newWorkedModel(t)
	m.transcript.addUser("task")
	m.spinner.start = time.Now().Add(-13 * time.Second)
	m = apply(t, m, turnEndMsg{
		msg: agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("answer")},
			Usage: &agentcore.Usage{
				InputTokens:         100000,
				OutputTokens:        172,
				IncludedCacheTokens: 84000,
				CacheReported:       true,
			},
			StopReason: agentcore.StopReasonEndTurn,
		},
		generation: 1584 * time.Millisecond,
	})
	m = apply(t, m, runEndMsg{})
	last := m.transcript.blocks[len(m.transcript.blocks)-1]
	if last.role != roleMeta {
		t.Fatalf("last block role = %v, want roleMeta", last.role)
	}
	for _, want := range []string{"13s · ", "108.6 tps", "↑100k ↓172", "cache hit 84%"} {
		if !strings.Contains(last.text, want) {
			t.Fatalf("live footer = %q, missing %q", last.text, want)
		}
	}
	if strings.Contains(last.text, "at API rates") {
		t.Fatalf("live footer showed cost without a catalog price: %q", last.text)
	}

	completed := time.Date(2026, 12, 22, 12, 0, 13, 0, time.UTC)
	history := []agentcore.Message{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("task")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("answer")},
			TurnStats: &agentcore.TurnStats{
				DurationMS:          13000,
				GenerationMS:        1584,
				InputTokens:         115000,
				UncachedInputTokens: 18400,
				OutputTokens:        172,
				CacheReadTokens:     96600,
				CacheReported:       true,
				CostUSD:             0.0098,
				CostKnown:           true,
			},
			TurnCompletedAt: completed.UnixMilli(),
		},
	}
	replay := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	seedTranscript(&replay.transcript, history)
	replayed := replay.transcript.blocks[len(replay.transcript.blocks)-1]
	if replayed.role != roleMeta {
		t.Fatalf("replayed footer role = %v, want roleMeta", replayed.role)
	}
	wantText := "13s · 108.6 tps · ↑115k ↓172 · cache hit 84% · ≈$0.0098 at API rates"
	if replayed.text != wantText {
		t.Fatalf("replayed footer = %q, want %q", replayed.text, wantText)
	}
}

func TestStampTurnStatsPreservesWorkedFooter(t *testing.T) {
	completed := time.Date(2026, 12, 22, 12, 2, 0, 0, time.Local)
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("done")},
		},
	}
	if _, ok := stampTurnFooter(msgs, completed, 2*time.Minute); !ok {
		t.Fatal("stampTurnFooter did not find the final assistant message")
	}
	stats := newTurnStats(2*time.Minute, 1500*time.Millisecond, runTokenUsage{
		InputTokens:         120000,
		UncachedInputTokens: 20000,
		OutputTokens:        150,
		CacheReadTokens:     100000,
		CacheReported:       true,
	}, 0.01, true)
	msg, ok := stampTurnStats(msgs, stats)
	if !ok || msg.TurnStats == nil || !msg.TurnHadWork || msg.TurnDurationMS != 120000 {
		t.Fatalf("stamped message = %+v ok=%t, want worked footer fields and TurnStats", msg, ok)
	}
	footer := recordedTurnFooter(msg)
	want := "Worked for 2m 00s · 12:02 · 100.0 tps · ↑120k ↓150 · cache hit 83% · ≈$0.0100 at API rates"
	if footer != want {
		t.Fatalf("recorded footer = %q, want %q", footer, want)
	}
}

func TestRecordedTurnFooterShortWorkedTurnDoesNotDuplicateStats(t *testing.T) {
	completed := time.Date(2026, 12, 22, 12, 0, 20, 0, time.Local)
	msg := agentcore.AssistantMessage{
		TurnDurationMS:  (20 * time.Second).Milliseconds(),
		TurnHadWork:     true,
		TurnCompletedAt: completed.UnixMilli(),
		TurnStats: &agentcore.TurnStats{
			DurationMS:          20000,
			GenerationMS:        1584,
			InputTokens:         115000,
			UncachedInputTokens: 18400,
			OutputTokens:        172,
			CacheReadTokens:     96600,
			CacheReported:       true,
			CostUSD:             0.0098,
			CostKnown:           true,
		},
	}
	want := "20s · 108.6 tps · ↑115k ↓172 · cache hit 84% · ≈$0.0098 at API rates"
	if got := recordedTurnFooter(msg); got != want {
		t.Fatalf("recorded footer = %q, want %q", got, want)
	}
}

func TestMetaFooterUsesMutedGrayStyle(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 24)
	text := "13s · 108.6 tps · ↑115k ↓172 · cache hit 84% · ≈$0.0098 at API rates"
	tr.addMeta(text)
	got := tr.renderBlock(0)
	want := tr.theme.System.Render(indentBlock(WrapToWidth(text, contentWidth(tr.width)), contentIndent))
	if got != want {
		t.Fatalf("roleMeta render = %q, want muted System style %q", got, want)
	}
	if got == tr.theme.Assistant.Render(indentBlock(WrapToWidth(text, contentWidth(tr.width)), contentIndent)) {
		t.Fatal("roleMeta footer must not use the assistant body style")
	}
}
