package tui

import (
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestStreamEmitterCoalescesTextAndFlushesBeforeEvents(t *testing.T) {
	ch := newEventChan()
	emitter := newStreamEmitter(ch, time.Hour)
	h := newStreamHandlerWithEmitter(ch, nil, emitter)
	h.OnText("Hel")
	h.OnText("lo")
	h.OnEvent(agentcore.ToolExecutionStartEvent{ToolCallID: "c1", ToolName: "read"})
	got := drain(ch)
	if len(got) != 2 {
		t.Fatalf("got %d msgs, want coalesced text + tool start: %#v", len(got), got)
	}
	if m, ok := got[0].(textDeltaMsg); !ok || m.delta != "Hello" {
		t.Fatalf("msg[0] = %#v, want coalesced Hello", got[0])
	}
	if m, ok := got[1].(toolStartMsg); !ok || m.id != "c1" {
		t.Fatalf("msg[1] = %#v, want toolStartMsg c1", got[1])
	}
	emitter.close()
}

func TestStreamEmitterCloseFlushesPendingText(t *testing.T) {
	ch := newEventChan()
	emitter := newStreamEmitter(ch, time.Hour)
	emitter.text("tail")
	emitter.close()
	got := drain(ch)
	if len(got) != 1 {
		t.Fatalf("got %d msgs after close, want pending text flush", len(got))
	}
	if m, ok := got[0].(textDeltaMsg); !ok || m.delta != "tail" {
		t.Fatalf("msg = %#v, want textDeltaMsg tail", got[0])
	}
}
