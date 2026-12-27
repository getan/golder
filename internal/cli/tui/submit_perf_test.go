package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/session"
)

type submitTestProvider struct {
	provider.Provider
	stream func(context.Context, provider.CompletionRequest) (*provider.AssistantMessageEventStream, error)
}

func (p submitTestProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	return p.stream(ctx, req)
}

func waitSubmitRunEnd(tb testing.TB, ch <-chan tea.Msg) runEndMsg {
	tb.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case msg := <-ch:
			if end, ok := msg.(runEndMsg); ok {
				return end
			}
		case <-deadline.C:
			tb.Fatal("run did not settle")
		}
	}
}

func TestEnterDoesNotWaitForPromptSave(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt bool
	}{
		{name: "save before first request"},
		{name: "interrupt while saving", interrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prompt = "Continue from the saved branch"
			store := newTestStore(t)
			history := resumedHistory(1)
			id := saveSession(t, store, history)
			header, before, err := store.LoadEntries(id)
			if err != nil {
				t.Fatal(err)
			}
			leaf := before[len(before)-1].ID
			providerStarted := make(chan struct{}, 1)
			stop := errors.New("fake provider stopped")
			s := &runSession{
				store: store, header: header, curLeaf: leaf, persisted: len(history),
				agentCtx: &agentcore.AgentContext{Messages: history},
				creds:    provider.NewCredentialStore(nil),
				live: &cli.LiveConfig{Model: "fake", Provider: submitTestProvider{stream: func(_ context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
					// Check on disk at the actual provider boundary, not just
					// after runEnd, which could mask a late save.
					_, entries, err := store.LoadEntries(id)
					if err != nil || len(entries) != len(before)+1 {
						return nil, errors.New("provider reached before the initial save")
					}
					select {
					case providerStarted <- struct{}{}:
					default:
					}
					return nil, stop
				}}},
			}
			m := resumedFixture(t, 1)
			m.session = s
			m.startRunFn = s.startRun
			m.interruptFn = s.interrupt
			m.input.SetValue(prompt)

			// Hold the writer mutex to simulate a stalled save, without timings
			// tied to file size or hardware. Enter and Esc must still return.
			s.persistMu.Lock()
			locked := true
			defer func() {
				if locked {
					s.persistMu.Unlock()
				}
			}()
			updated := make(chan tea.Model, 1)
			go func(initial Model) {
				next, _ := initial.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
				updated <- next
			}(m)
			select {
			case next := <-updated:
				m = next.(Model)
			case <-time.After(5 * time.Second):
				t.Fatal("Enter blocked on the session save")
			}
			if !m.running || m.input.Value() != "" || !strings.Contains(m.View().Content, prompt) {
				t.Fatal("the first frame did not show the submitted prompt and running state")
			}
			select {
			case <-providerStarted:
				t.Fatal("provider started while the prompt save was blocked")
			default:
			}
			if tc.interrupt {
				m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
				if !m.interruptRequested {
					t.Fatal("Esc did not interrupt the pending run")
				}
			}
			s.persistMu.Unlock()
			locked = false

			end := waitSubmitRunEnd(t, m.runCh)
			select {
			case <-providerStarted:
				if tc.interrupt {
					t.Fatal("provider started after interrupt")
				}
			default:
				if !tc.interrupt {
					t.Fatalf("provider was never called: %v", end.err)
				}
			}
			if tc.interrupt && !errors.Is(end.err, context.Canceled) {
				t.Fatalf("run error = %v, want cancellation", end.err)
			}
			m = apply(t, m, end)
			_, entries, err := store.LoadEntries(id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.interrupt {
				if len(entries) != len(before) {
					t.Fatalf("saved entries after pre-response interrupt = %d, want %d", len(entries), len(before))
				}
				if got := m.input.Value(); got != prompt {
					t.Errorf("composer after interrupt = %q, want restored prompt", got)
				}
				return
			}
			if len(entries) != len(before)+1 {
				t.Fatalf("saved entries = %d, want %d", len(entries), len(before)+1)
			}
			last := entries[len(before)]
			user, ok := last.Message.(agentcore.UserMessage)
			if !ok || last.ParentID != leaf || agentcore.ContentToText(user.Content) != prompt {
				t.Fatal("initial save did not append the accepted prompt to the resumed branch")
			}
		})
	}
}

// BenchmarkResumedEnter measures time spent on the UI goroutine between Enter
// and the next frame, excluding setup, run completion, and provider latency.
func BenchmarkResumedEnter(b *testing.B) {
	r, err := redact.New(redact.Config{Mode: redact.Redact})
	if err != nil {
		b.Fatal(err)
	}
	previous := redact.Default()
	redact.SetDefault(r)
	b.Cleanup(func() { redact.SetDefault(previous) })
	store, err := session.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	h := session.SessionHeader{ID: "resumed-enter", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	history := resumedHistory(900)
	body := agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("ordinary local build output line\n", 2048))}
	for i := 2; i < len(history); i += 3 {
		result := history[i].(agentcore.ToolResultMessage)
		result.Content = body
		history[i] = result
	}
	if err := store.Save(h, history); err != nil {
		b.Fatal(err)
	}
	_, entries, err := store.LoadEntries(h.ID)
	if err != nil {
		b.Fatal(err)
	}
	s := &runSession{
		store: store, header: h,
		curLeaf: entries[len(entries)-1].ID, persisted: len(history),
		agentCtx: &agentcore.AgentContext{Messages: history},
		live:     &cli.LiveConfig{Model: "fake"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		m := resumedFixture(b, 900)
		m.startRunFn = s.startRun
		m.input.SetValue("Continue from here")
		// No network: the fake provider waits for cancellation. The wait for
		// runEnd below keeps subsequent iterations serialized.
		s.live.Provider = submitTestProvider{stream: func(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		b.StartTimer()
		next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = next.(Model)
		_ = m.View()
		b.StopTimer()
		s.interrupt()
		waitSubmitRunEnd(b, m.runCh)
	}
}
