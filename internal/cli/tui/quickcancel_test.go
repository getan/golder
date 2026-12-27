package tui

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/provider"
)

// quickCancelProvider blocks its first request until cancelled (simulating a
// prompt interrupted before any visible assistant body text) and answers the
// second with a short completed turn. It records each request's messages for
// assertions.
type quickCancelProvider struct {
	provider.Provider
	started  chan struct{}
	mu       sync.Mutex
	attempts int
	requests []provider.CompletionRequest
}

func (p *quickCancelProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	req.Context.Messages = slices.Clone(req.Context.Messages)
	p.mu.Lock()
	p.attempts++
	attempt := p.attempts
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	if attempt == 1 {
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
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent("second answer")},
		}})
	}()
	return s, nil
}

func settleRunMessages(t *testing.T, m Model) Model {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case raw := <-m.runCh:
			next, _ := m.Update(raw)
			m = next.(Model)
			if _, ok := raw.(runEndMsg); ok {
				return m
			}
		case <-deadline:
			t.Fatal("run did not settle")
		}
	}
}

func messagesContainText(msgs []agentcore.Message, want string) bool {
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

// TestPreResponseInterruptRollsBackAndNextRequestIsClean drives the real TUI
// session path: a prompt cancelled before any visible assistant body text must
// disappear from the live context, the persisted session tree, and the next
// model request, while its text returns to the composer.
func TestPreResponseInterruptRollsBackAndNextRequestIsClean(t *testing.T) {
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
	store := newTestStore(t)
	id := saveSession(t, store, history)
	header, before, err := store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	leaf := before[len(before)-1].ID
	prov := &quickCancelProvider{started: make(chan struct{}, 1)}
	s := &runSession{
		store: store, header: header, curLeaf: leaf, persisted: len(history),
		agentCtx: &agentcore.AgentContext{Messages: slices.Clone(history)},
		creds:    provider.NewCredentialStore(nil),
		live:     &cli.LiveConfig{Model: "fake", Provider: prov},
	}
	m := NewModel(Options{Model: "fake", ProviderName: "fake"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = next.(Model)
	m.session = s
	m.startRunFn = s.startRun
	m.interruptFn = s.interrupt
	m.input.SetValue("typo prompt")

	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if !m.running || m.input.Value() != "" {
		t.Fatalf("submit state: running=%t composer=%q", m.running, m.input.Value())
	}
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start")
	}
	// The accepted prompt is persisted before the provider request, as before.
	if _, entries, err := store.LoadEntries(id); err != nil || len(entries) != len(before)+1 {
		t.Fatalf("entries before cancel = %d (err %v), want %d", len(entries), err, len(before)+1)
	}

	next, _ = m.Update(keyPress("ctrl+c"))
	m = next.(Model)
	if !m.interruptRequested {
		t.Fatal("Ctrl+C did not request the interrupt")
	}
	m = settleRunMessages(t, m)

	if m.running {
		t.Fatal("model still running after runEndMsg")
	}
	if got := m.input.Value(); got != "typo prompt" {
		t.Errorf("composer after pre-response interrupt = %q, want restored draft", got)
	}
	for _, b := range m.transcript.blocks {
		if b.role == roleUser && b.text == "typo prompt" {
			t.Error("cancelled prompt block still present in transcript")
		}
	}
	if len(s.agentCtx.Messages) != len(history) {
		t.Fatalf("live context has %d messages, want pre-turn %d", len(s.agentCtx.Messages), len(history))
	}
	if s.curLeaf != leaf || s.persisted != len(history) {
		t.Errorf("session cursor after rollback = (%q, %d), want (%q, %d)", s.curLeaf, s.persisted, leaf, len(history))
	}
	_, after, err := store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("on-disk entries after rollback = %d, want pre-turn %d", len(after), len(before))
	}
	_, transcript, err := store.LoadTranscript(id)
	if err != nil {
		t.Fatal(err)
	}
	if messagesContainText(transcript, "typo prompt") {
		t.Error("cancelled prompt survived in the persisted transcript")
	}

	// The next prompt must start from the restored pre-turn branch and its
	// model request must not carry the cancelled text.
	m.input.SetValue("next prompt")
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	m = settleRunMessages(t, m)

	prov.mu.Lock()
	requests := slices.Clone(prov.requests)
	prov.mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("provider requests = %d, want at least 2", len(requests))
	}
	second := requests[1].Context.Messages
	if messagesContainText(second, "typo prompt") {
		t.Error("next model request still carries the cancelled prompt")
	}
	if !messagesContainText(second, "next prompt") || !messagesContainText(second, "earlier question") {
		t.Error("next model request lost the pre-turn history or the new prompt")
	}
	_, transcript, err = store.LoadTranscript(id)
	if err != nil {
		t.Fatal(err)
	}
	if messagesContainText(transcript, "typo prompt") {
		t.Error("cancelled prompt reappeared in the persisted transcript")
	}
	if !messagesContainText(transcript, "next prompt") || !messagesContainText(transcript, "second answer") {
		t.Error("successful next turn was not persisted")
	}
}

// TestRollbackPreTurnRestoresSnapshotAfterContextRewrite covers the reason the
// rollback keeps a pre-turn snapshot instead of only a message count: if the
// run rewrote the context (compaction) before the user cancelled, the restored
// conversation and persisted tree must still be the exact pre-turn state.
func TestRollbackPreTurnRestoresSnapshotAfterContextRewrite(t *testing.T) {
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
	store := newTestStore(t)
	id := saveSession(t, store, history)
	header, before, err := store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	leaf := before[len(before)-1].ID
	s := &runSession{
		store: store, header: header, curLeaf: leaf, persisted: len(history),
		agentCtx: &agentcore.AgentContext{Messages: history},
		live:     &cli.LiveConfig{Model: "fake", ProviderName: "fake"},
	}
	s.preTurnLeaf = leaf
	s.preTurnPersisted = len(history)
	s.preTurnMessages = s.agentCtx.Messages[:len(s.agentCtx.Messages):len(s.agentCtx.Messages)]

	s.agentCtx.Messages = append(s.agentCtx.Messages,
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("typo prompt")},
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewThinkingContent("thinking only")},
		},
	)
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	// A compaction-like rewrite replaces the context with a shorter, distinct
	// slice before the cancel rolls the turn back.
	s.agentCtx.Messages = agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("compacted placeholder")},
	}}

	if err := s.rollbackPreTurn(); err != nil {
		t.Fatalf("rollbackPreTurn: %v", err)
	}
	if len(s.agentCtx.Messages) != len(history) {
		t.Fatalf("context length after rollback = %d, want %d", len(s.agentCtx.Messages), len(history))
	}
	if messagesContainText(s.agentCtx.Messages, "typo prompt") || messagesContainText(s.agentCtx.Messages, "compacted placeholder") {
		t.Error("rollback did not restore the exact pre-turn context")
	}
	if !messagesContainText(s.agentCtx.Messages, "earlier question") || !messagesContainText(s.agentCtx.Messages, "earlier answer") {
		t.Error("rollback lost pre-turn history")
	}
	if s.curLeaf != leaf || s.persisted != len(history) {
		t.Errorf("cursor after rollback = (%q, %d), want (%q, %d)", s.curLeaf, s.persisted, leaf, len(history))
	}
	if s.preTurnMessages != nil {
		t.Error("pre-turn snapshot was not released after rollback")
	}
	_, after, err := store.LoadEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("on-disk entries after rollback = %d, want %d", len(after), len(before))
	}
	_, transcript, err := store.LoadTranscript(id)
	if err != nil {
		t.Fatal(err)
	}
	if messagesContainText(transcript, "typo prompt") {
		t.Error("rolled-back prompt survived in the persisted transcript")
	}
}

// TestInterruptRollbackDependsOnVisibleBodyText pins the exact boundary: only
// visible assistant body text keeps the interrupted prompt. Hidden reasoning
// tokens, tool calls, compaction, and thinking-only turn ends still roll back
// and restore the draft, because from the person's perspective no answer has
// been shown yet.
func TestInterruptRollbackDependsOnVisibleBodyText(t *testing.T) {
	cases := []struct {
		name        string
		msgs        []tea.Msg
		wantRestore bool
	}{
		{
			name:        "streamed body text",
			msgs:        []tea.Msg{textDeltaMsg{delta: "partial answer"}},
			wantRestore: false,
		},
		{
			name: "final body text",
			msgs: []tea.Msg{turnEndMsg{msg: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewTextContent("full answer")},
			}}},
			wantRestore: false,
		},
		{
			name:        "whitespace-only text delta",
			msgs:        []tea.Msg{textDeltaMsg{delta: " \n\t"}},
			wantRestore: true,
		},
		{
			name:        "reasoning tokens",
			msgs:        []tea.Msg{tokenDeltaMsg{chars: 12}},
			wantRestore: true,
		},
		{
			name:        "tool announce",
			msgs:        []tea.Msg{toolAnnounceMsg{id: "call-1", name: "bash"}},
			wantRestore: true,
		},
		{
			name: "thinking-only turn end",
			msgs: []tea.Msg{turnEndMsg{msg: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewThinkingContent("still thinking")},
			}}},
			wantRestore: true,
		},
		{
			name:        "compaction start",
			msgs:        []tea.Msg{compactionStartMsg{}},
			wantRestore: true,
		},
		{
			name:        "aborted empty turn end",
			msgs:        []tea.Msg{turnEndMsg{msg: abortedTurn()}},
			wantRestore: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const prompt = "typed prompt"
			ch := make(chan tea.Msg, 1)
			m := NewModel(Options{})
			m.startRunFn = func(string, *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
				return ch, nil
			}
			m.input.SetValue(prompt)
			next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = next.(Model)
			for _, ev := range tc.msgs {
				next, _ = m.Update(ev)
				m = next.(Model)
			}
			next, _ = m.Update(keyPress("ctrl+c"))
			m = next.(Model)
			if !m.interruptRequested {
				t.Fatal("Ctrl+C did not request the interrupt")
			}
			next, _ = m.Update(runEndMsg{err: context.Canceled})
			m = next.(Model)

			found := false
			for _, b := range m.transcript.blocks {
				if b.role == roleUser && b.text == prompt {
					found = true
					break
				}
			}
			if tc.wantRestore {
				if got := m.input.Value(); got != prompt {
					t.Errorf("composer = %q, want restored prompt", got)
				}
				if found {
					t.Error("cancelled prompt block survived even though no body text was shown")
				}
				return
			}
			if got := m.input.Value(); got != "" {
				t.Errorf("composer = %q, want empty (draft must not be restored after body text)", got)
			}
			if !found {
				t.Error("interrupted prompt block disappeared even though body text had been shown")
			}
		})
	}
}
