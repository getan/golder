package mygoui

import (
	"fmt"
	"testing"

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
	a.loadEarlierTranscript(200)
	visible = a.transcriptRowsForWindow(rows)
	if len(visible) != 600 || visible[0].key != "row-000" {
		t.Fatalf("loading earlier rows did not reach the head: len=%d first=%q", len(visible), visible[0].key)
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
