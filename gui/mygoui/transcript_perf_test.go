package mygoui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/gui/appsession"
)

// A Tester input includes layout and any settling passes, not GPU presentation.
func BenchmarkConversation(b *testing.B) {
	for _, chats := range []int{0, 300} {
		b.Run(fmt.Sprintf("Scroll/chats=%d", chats), func(b *testing.B) {
			a := coldBashApp()
			for i := range chats {
				cwd := a.project
				if i%3 != 0 {
					cwd = "/tmp/other"
				}
				id := fmt.Sprintf("chat-%d", i)
				a.sessions = append(a.sessions, appsession.SessionSummary{ID: id, Title: id, Cwd: cwd})
			}
			tt := ui.NewTester(a.view, 1200, 600)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				dy := float32(-48)
				if i/90%2 == 1 {
					dy = -dy
				}
				tt.Scroll(700, 200, 0, dy)
			}
		})
	}
	b.Run("Stream", func(b *testing.B) {
		a := coldBashApp()
		a.status.Running, a.status.RunID = true, "active"
		item := appsession.Item{ID: "active-reply", Kind: appsession.ItemAssistant}
		a.applyEvent(appsession.Event{Kind: appsession.EventItemAdded, Item: &item})
		tt := ui.NewTester(a.view, 1200, 600)
		text := strings.Repeat("**Result** for `main.go` in the current project.\n\n", 24)
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			item.Text = text[:200+i%900]
			a.applyEvent(appsession.Event{Kind: appsession.EventItemUpdated, Item: &item})
			tt.Frame()
		}
	})
}

func TestSettledToolOutputUsesStableFormattedCache(t *testing.T) {
	a := testApp()
	st := &appsession.ToolState{ID: "cached-read", Name: "read"}
	raw := `{"path":"main.go","lines":[1,2,3]}`
	first := a.prettyToolOutput(st, raw)
	entry, ok := a.toolOutputCache[st.ID]
	if !ok || entry.source != raw || entry.display != first {
		t.Fatal("read output was not cached")
	}
	if got := a.prettyToolOutput(st, raw); got != first {
		t.Fatal("settled tool output changed across cached renders")
	}
	if got := a.prettyToolOutput(st, raw+" "); got == first {
		t.Fatal("changed tool output reused stale formatted text")
	}
}
