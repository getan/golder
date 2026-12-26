package mygoui

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/gui/appsession"
)

func TestTranscriptHistoryWindowLoadsEarlierRows(t *testing.T) {
	a := testApp()
	rows := make([]transcriptRow, 600)
	for i := range rows {
		rows[i] = transcriptRow{key: fmt.Sprintf("row-%03d", i)}
	}
	visible := a.transcriptRowsForWindow(rows)
	if len(visible) != 401 || visible[0].historyBefore != 200 || visible[1].key != "row-200" {
		t.Fatalf("unexpected tail window: len=%d first=%+v second=%q", len(visible), visible[0], visible[1].key)
	}
	a.list = &transcriptWindow{started: true, first: 3, last: 8}
	if !a.loadEarlierTranscriptIfNeeded(visible) {
		t.Fatal("near the top did not load earlier rows")
	}
	visible = a.transcriptRowsForWindow(rows)
	if len(visible) != 600 || visible[0].key != "row-000" {
		t.Fatalf("loading earlier rows did not reach the head: len=%d first=%q", len(visible), visible[0].key)
	}
}

// This headless GUI test needs no PTY. Separate PTY integration tests require
// a capable environment; when a sandbox denies PTY allocation, their results
// are unavailable rather than passing, and must be checked in a capable CI.
func TestTranscriptAutomaticallyPrependsHistory(t *testing.T) {
	a := testApp()
	a.status.SessionID = "long-history"
	for i := range 1000 {
		id := fmt.Sprintf("history-%04d", i)
		a.items = append(a.items, appsession.Item{ID: id, Kind: appsession.ItemAssistant, Text: id, Done: true})
		a.index[id] = i
	}
	tt := ui.NewTester(a.view, 1200, 600)
	tt.Frame()
	if a.transcriptStart != 600 {
		t.Fatalf("initial window starts at %d, want 600", a.transcriptStart)
	}
	if tt.HasText("Load earlier messages") {
		t.Fatal("history still requires a button")
	}
	// Scroll to the top of the loaded window just as an upward gesture does.
	a.list.state.ScrollTo(2, ui.Start)
	for range 6 {
		tt.Frame()
	}
	if a.transcriptStart != 400 {
		t.Fatalf("near-top scroll did not prepend one page: start=%d", a.transcriptStart)
	}
	if _, ok := tt.Find("history-0601"); !ok {
		t.Fatalf("prepending lost the visible anchor: visible=%d..%d", a.list.first, a.list.last)
	}
	if a.list.follow {
		t.Fatal("prepending unexpectedly followed the live tail")
	}
	a.list.state.ScrollTo(2, ui.Start)
	for range 6 {
		tt.Frame()
	}
	if a.transcriptStart != 200 {
		t.Fatalf("second page did not load: start=%d", a.transcriptStart)
	}
}

func TestUpwardScrollKeepsHistoryAnchorAcrossPrepend(t *testing.T) {
	a := testApp()
	a.status.SessionID = "history-scroll"
	for i := range 1000 {
		id := fmt.Sprintf("history-%04d", i)
		a.items = append(a.items, appsession.Item{ID: id, Kind: appsession.ItemAssistant, Text: id, Done: true})
		a.index[id] = i
	}
	tt := ui.NewTester(a.view, 1200, 600)
	tt.Frame()
	a.list.state.ScrollTo(8, ui.Start)
	for range 4 {
		tt.Frame()
	}
	if _, ok := tt.Find("history-0607"); !ok {
		t.Fatalf("initial anchor missing: %q", tt.Texts())
	}
	tt.Scroll(700, 200, 0, -100)
	tt.Frame()
	before, ok := tt.Find("history-0607")
	if !ok {
		t.Fatal("scroll lost the anchor before loading")
	}
	for range 6 {
		tt.Frame()
	}
	after, ok := tt.Find("history-0607")
	if a.transcriptStart != 400 || !ok || abs32(after.Y-before.Y) > 2 {
		t.Fatalf("prepend moved anchor: start=%d found=%t before=%v after=%v", a.transcriptStart, ok, before.Y, after.Y)
	}
}

func TestToggleAllTranscriptDetailsRespectsPinnedApproval(t *testing.T) {
	a := testApp()
	a.items = []appsession.Item{
		{ID: "thinking", Kind: appsession.ItemThinking, Text: "reasoning", Done: true},
		{ID: "tool", Kind: appsession.ItemTool, Done: true, Tool: &appsession.ToolState{ID: "tool", Name: "bash"}},
	}
	a.index = map[string]int{"thinking": 0, "tool": 1}
	a.toolPinned["tool"] = true
	a.toolOpen["tool"] = true
	a.toggleAllTranscriptDetails()
	if !a.thinkingOpen["thinking"] || !a.toolOpen["tool"] {
		t.Fatal("fold-all did not open the turn or preserve the pinned tool")
	}
	a.toggleAllTranscriptDetails()
	if a.thinkingOpen["thinking"] || !a.toolOpen["tool"] {
		t.Fatal("second fold-all did not close ordinary details or preserve pinned approval")
	}
}
