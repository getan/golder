package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/memory"
)

func recallInput(text string) agentcore.UserMessage {
	return agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent(text)})
}

func TestSelectiveRecallScopeAndIntent(t *testing.T) {
	st := openMemoryStore(t, map[string]string{
		filepath.Join("global", "user", "format.md"):              "团队输出格式偏好：一律用三栏表格。",
		filepath.Join("global", "notes", "release.md"):            "Global release policy must not be used for this project.",
		filepath.Join("projects", "p", "notes", "release.md"):     "Release convention: always sign the archive before publication.",
		filepath.Join("projects", "other", "notes", "install.md"): "Installation convention: must use the unrelated installer.",
		filepath.Join("projects", "p", "notes", "logging.md"):     "Logging output example from an old command.",
	})
	p := &MemoryReminderProvider{Store: st, SessionID: "s", Scopes: memory.DefaultScopes("p", "s"), MinUnits: 2, MinOverlap: 2}
	ctx := context.Background()
	for _, tc := range []struct {
		text, want string
		queries    int
	}{
		{"修复目前的发布测试", "", 0},
		{"Continue the previous testing task", "", 0},
		{"Follow the prior release convention", "sign the archive", 1},
		{"Follow the prior installation convention", "", 1},
		{"Follow the prior logging rules", "", 1},
		{"按我平常给团队的格式输出", "三栏表格", 1},
	} {
		t.Run(tc.text, func(t *testing.T) {
			before := MemoryRecallStats()
			msgs := agentcore.MessageList{recallInput(tc.text)}
			body, ok := p.Reminder(ctx, msgs)
			if ok != (tc.want != "") || !strings.Contains(body, tc.want) || len([]rune(body)) > 400 {
				t.Fatalf("recall = %q, %v, want %q", body, ok, tc.want)
			}
			if _, ok := p.Reminder(ctx, msgs); ok {
				t.Fatal("same input fired again")
			}
			if _, ok := p.Reminder(ctx, append(msgs, userMsgs(tc.text)...)); ok {
				t.Fatal("synthetic user role fired")
			}
			if got := MemoryRecallStats(); got.Queries-before.Queries != tc.queries || got.LastQuery != "" {
				t.Fatalf("unexpected recall stats: %+v", got)
			}
		})
	}
	before := MemoryRecallStats().Queries
	msgs := agentcore.MessageList{
		agentcore.CompactionMessage{Summary: "Installation convention: the installer must be signed."},
		recallInput("Follow the previous installation convention"),
	}
	if _, ok := p.Reminder(ctx, msgs); ok || MemoryRecallStats().Queries != before {
		t.Fatal("did not abstain when the summary already contained the convention")
	}
}

func TestSelectiveRecallIsRequestOnlyAndDeduplicatesSource(t *testing.T) {
	st := openMemoryStore(t, map[string]string{
		filepath.Join("projects", "p", "notes", "release.md"): "Release convention: always sign the archive.",
	})
	p := &MemoryReminderProvider{Store: st, SessionID: "s", Scopes: memory.DefaultScopes("p", "s")}
	input := recallInput("Follow the prior release convention")
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{input}}
	seen := reminderTextsInRequest(t, NewReminderRegistry(p), ctx)
	if !strings.Contains(strings.Join(seen, "\n"), "sign the archive") {
		t.Fatalf("request missed the reminder: %q", seen)
	}
	if len(ctx.Messages) != 2 || ctx.Messages[0].(agentcore.UserMessage).InputID != input.InputID {
		t.Fatalf("reminder changed the transcript: %+v", ctx.Messages)
	}
	if body, ok := p.Reminder(context.Background(), agentcore.MessageList{recallInput("Follow the prior release convention")}); ok || body != "" || MemoryRecallStats().LastReason != "source already recalled" {
		t.Fatalf("source was recalled again: %q, %v", body, ok)
	}
}

func TestSelectiveRecallDurableMissAndCooldown(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "index.db")
	open := func() *memory.Store {
		s, err := memory.Open(path, root, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	p := &MemoryReminderProvider{Store: open(), SessionID: "s"}
	start := time.Unix(1000, 0)
	first := recallInput("Use my usual format")
	check := func(msg agentcore.UserMessage, at time.Time, queried bool) {
		t.Helper()
		before := MemoryRecallStats().Queries
		_, hit := p.selectiveRecall(context.Background(), agentcore.MessageList{msg}, at)
		got := MemoryRecallStats().Queries - before
		if hit || (got == 1) != queried {
			t.Fatalf("hit=%v queries=%d want query=%v (stats %+v)", hit, got, queried, MemoryRecallStats())
		}
	}
	check(first, start, true)
	if err := p.Store.Close(); err != nil {
		t.Fatal(err)
	}
	p = &MemoryReminderProvider{Store: open(), SessionID: "s"}
	check(first, start.Add(time.Hour), false)
	check(recallInput("Use my usual format"), start.Add(time.Hour), false) // enough time, not enough inputs
	for range 4 {
		check(recallInput("continue"), start.Add(time.Minute), false)
	}
	check(recallInput("Use my usual format"), start.Add(9*time.Minute), false)
	check(recallInput("Use my usual format"), start.Add(10*time.Minute), true)
	for range 6 {
		check(recallInput("continue"), start.Add(time.Hour), false)
	}
	check(recallInput("Use my usual format"), start.Add(time.Hour), false)
	p.SessionID = "separate-session"
	check(first, start.Add(time.Hour), true)
}
