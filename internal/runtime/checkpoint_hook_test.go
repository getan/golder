package runtime

// Tests for RunConfig.Checkpoint, the mid-run persistence seam: the loop must
// hand the conversation to the hook at each turn boundary (assistant finalized,
// tool results appended) and flag a call that follows an in-place compaction so
// the persister can distinguish the saved marker from ordinary appends.

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/compaction"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/session"
)

// checkpointCall records one hook invocation: the context length at call time
// and whether the call followed a context rewrite.
type checkpointCall struct {
	length    int
	compacted bool
}

// TestCheckpointHookFiresAtTurnBoundaries drives a text→tool→text run and
// asserts the hook fires after the assistant message is finalized, after tool
// results are appended, and again after the next assistant message — each time
// with the conversation as of that boundary.
func TestCheckpointHookFiresAtTurnBoundaries(t *testing.T) {
	p := &fauxProvider{
		name:   "faux",
		models: []provider.Model{{Provider: "faux", ID: "faux"}},
		turns: []fauxTurn{
			toolCallTurn("call-1", "echo", `{}`),
			textTurn("all done"),
		},
	}
	cfg := newFauxRunCfg(p, echoTool("echo", agentcore.ToolExecutionParallel, false))
	var calls []checkpointCall
	cfg.Checkpoint = func(_ context.Context, agentCtx *agentcore.AgentContext, compacted bool) {
		calls = append(calls, checkpointCall{length: len(agentCtx.Messages), compacted: compacted})
	}
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("start")}},
	}}

	_, msgs := collectStream(t, agentLoop(context.Background(), agentCtx, cfg))

	// Boundaries: user+assistant(tool call) → +tool result → +final assistant.
	want := []int{2, 3, 4}
	if len(calls) != len(want) {
		t.Fatalf("checkpoint calls = %d (%+v), want %d", len(calls), calls, len(want))
	}
	for i, w := range want {
		if calls[i].length != w {
			t.Errorf("checkpoint %d saw %d messages, want %d (%+v)", i, calls[i].length, w, calls)
		}
		if calls[i].compacted {
			t.Errorf("checkpoint %d must not be flagged compacted in a run without compaction", i)
		}
	}
	if last := calls[len(calls)-1].length; last != 1+len(msgs) {
		t.Errorf("last checkpoint saw %d messages, want the full run (%d)", last, 1+len(msgs))
	}
}

// TestCheckpointHookSignalsCompactionRebase mirrors the auto-compaction trigger
// test and asserts the hook is told only after the marker has been committed.
func TestCheckpointHookSignalsCompactionRebase(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = summaryStream("## Goal\ncompacted")
	cfg.ContextWindow = 2000
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}

	const seeded = 12
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := session.SessionHeader{ID: "runtime-test"}
	var writeErr error
	cfg.PersistCompaction = func(before agentcore.MessageList, summary agentcore.CompactionMessage) error {
		_, writeErr = store.AppendCompaction(h, "", 0, before, summary)
		return writeErr
	}
	var calls []checkpointCall
	cfg.Checkpoint = func(_ context.Context, agentCtx *agentcore.AgentContext, compacted bool) {
		calls = append(calls, checkpointCall{length: len(agentCtx.Messages), compacted: compacted})
	}

	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(seeded, 800)}
	_, produced := collectStream(t, agentLoop(context.Background(), agentCtx, cfg))
	if len(produced) != 1 || produced[0].Role() != agentcore.RoleAssistant {
		t.Fatalf("compaction lost or duplicated run output: %+v", produced)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	_, transcript, err := store.LoadTranscript(h.ID)
	if err != nil || len(transcript) != seeded+1 {
		t.Fatalf("raw history was lost: %d messages, %v", len(transcript), err)
	}

	if len(calls) < 2 {
		t.Fatalf("checkpoint calls = %d (%+v), want at least an assistant boundary and a rebase", len(calls), calls)
	}
	first := calls[0]
	if first.compacted || first.length != seeded+1 {
		t.Errorf("first checkpoint = %+v, want the assistant finalized on the seeded context (%d)", first, seeded+1)
	}
	last := calls[len(calls)-1]
	if !last.compacted {
		t.Fatalf("last checkpoint %+v must be flagged compacted", last)
	}
	if last.length >= seeded {
		t.Errorf("rebased checkpoint saw %d messages, want the compacted (smaller) context under %d", last.length, seeded)
	}
	// The rebase call must observe the rewritten context, not the original.
	if role := agentCtx.Messages[0].Role(); role != agentcore.RoleCompaction {
		t.Errorf("context after the rebase checkpoint starts with %q, want a compaction checkpoint", role)
	}
}

func TestAutoCompactionPersistenceFailureKeepsContextAndSkipsMemory(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = summaryStream("## Goal\ncompacted")
	cfg.ContextWindow = 2000
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
	cfg.SessionID, cfg.MemoryRoot = "failed-save", t.TempDir()
	cfg.PersistCompaction = func(agentcore.MessageList, agentcore.CompactionMessage) error { return errors.New("write failed") }
	ctx := &agentcore.AgentContext{Messages: bigUserMessages(12, 800)}
	ev := findCompaction(collectEvents(t, agentLoop(context.Background(), ctx, cfg)))
	if ev == nil || ev.ErrorMessage == "" || len(ctx.Messages) != 13 || ctx.Messages[0].Role() != agentcore.RoleUser {
		t.Fatalf("failed save changed the window: event=%+v, len=%d", ev, len(ctx.Messages))
	}
	if _, err := os.Stat(CheckpointPath(cfg.SessionID, cfg.MemoryRoot)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory checkpoint should not be written after failure: %v", err)
	}
}
