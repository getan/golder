package repl

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/provider"
)

// quickCancelREPLProvider blocks its first request until cancelled (a prompt
// interrupted before any assistant body text) and answers the second with a
// short completed turn. It records each request's messages for assertions.
type quickCancelREPLProvider struct {
	started  chan struct{}
	mu       sync.Mutex
	calls    int
	requests []provider.CompletionRequest
}

func (p *quickCancelREPLProvider) Name() string { return "faux" }
func (p *quickCancelREPLProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "faux", ID: "faux"}}
}

func (p *quickCancelREPLProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	req.Context.Messages = slices.Clone(req.Context.Messages)
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	if call == 1 {
		select {
		case p.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		defer s.Close()
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		withText := partial
		withText.Content = agentcore.ContentList{agentcore.NewTextContent("second answer")}
		final := withText
		final.StopReason = agentcore.StopReasonEndTurn
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: partial})
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: withText})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
	}()
	return s, nil
}

func replMessagesContainText(msgs []agentcore.Message, want string) bool {
	for _, m := range msgs {
		switch v := m.(type) {
		case agentcore.UserMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		case agentcore.AssistantMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		}
	}
	return false
}

// TestStreamRunPreResponseInterruptRollsBackContext verifies the REPL's half of
// the rule: a prompt cancelled before any assistant body text is removed from
// the live context (and its cursor restored), and the next prompt's model
// request does not carry it.
func TestStreamRunPreResponseInterruptRollsBackContext(t *testing.T) {
	prov := &quickCancelREPLProvider{started: make(chan struct{}, 1)}
	deps, _ := newTestDeps(t, prov)
	history := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("earlier question")},
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("earlier answer")},
		},
	}
	deps.agentCtx.Messages = slices.Clone(history)
	deps.curLeaf = "leaf-before"
	deps.persisted = len(history)

	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	done := make(chan bool, 1)
	go func() {
		done <- streamRun(ctx, &out, &deps, "typo prompt")
	}()
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start")
	}
	cancel()
	select {
	case quick := <-done:
		if !quick {
			t.Fatal("streamRun returned false for a pre-response interrupt, want rollback")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("streamRun did not settle after cancellation")
	}

	if len(deps.agentCtx.Messages) != len(history) {
		t.Fatalf("context has %d messages after rollback, want %d", len(deps.agentCtx.Messages), len(history))
	}
	if replMessagesContainText(deps.agentCtx.Messages, "typo prompt") {
		t.Error("rolled-back context still contains the cancelled prompt")
	}
	if deps.curLeaf != "leaf-before" || deps.persisted != len(history) {
		t.Errorf("cursor after rollback = (%q, %d), want (%q, %d)",
			deps.curLeaf, deps.persisted, "leaf-before", len(history))
	}
	if !strings.Contains(out.String(), ui.InterruptNotice) {
		t.Errorf("interrupt notice missing from output:\n%s", out.String())
	}

	// The next prompt must start from the restored pre-turn context.
	var nextOut bytes.Buffer
	if quick := streamRun(context.Background(), &nextOut, &deps, "next prompt"); quick {
		t.Fatal("normal completed turn reported a quick-cancel rollback")
	}
	prov.mu.Lock()
	requests := slices.Clone(prov.requests)
	prov.mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("provider requests = %d, want at least 2", len(requests))
	}
	second := requests[1].Context.Messages
	if replMessagesContainText(second, "typo prompt") {
		t.Error("next model request still carries the cancelled prompt")
	}
	if !replMessagesContainText(second, "next prompt") || !replMessagesContainText(second, "earlier question") {
		t.Error("next model request lost the pre-turn history or the new prompt")
	}
	if replMessagesContainText(deps.agentCtx.Messages, "typo prompt") {
		t.Error("rolled-back prompt reappeared in the live context")
	}
}

func TestLineEditorPrefillRestoresDraft(t *testing.T) {
	e := editorWithInput("\r")
	e.prefill = "wrong prompt"
	got, err := e.editLoop("> ")
	if err != nil {
		t.Fatalf("editLoop: %v", err)
	}
	if got != "wrong prompt" {
		t.Fatalf("submitted prefilled buffer = %q, want %q", got, "wrong prompt")
	}
	if e.prefill != "" {
		t.Errorf("prefill was not consumed: %q", e.prefill)
	}
}
