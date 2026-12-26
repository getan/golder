package mygoui

import (
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/golderhome"
)

func TestCompactionSummaryIsCollapsedAndSelectable(t *testing.T) {
	a := testApp()
	a.items = []appsession.Item{{ID: "compact", Kind: appsession.ItemCompaction, Text: "Context compacted: 1234 tokens before", Details: "Full saved summary", Done: true}}
	tt := ui.NewTester(a.view, 1200, 800)
	if !tt.HasText("Context compacted: 1234 tokens before") || tt.HasText("Full saved summary") {
		t.Fatalf("compaction should start collapsed: %q", tt.Texts())
	}
	if text := a.allTranscriptText(a.projectedTranscriptRows()); strings.Contains(text, "Full saved summary") {
		t.Fatalf("collapsed summary included in select-all: %q", text)
	}
	if err := tt.Click("Context compacted: 1234 tokens before"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Full saved summary") || !strings.Contains(a.allTranscriptText(a.projectedTranscriptRows()), "Full saved summary") {
		t.Fatalf("expanded summary missing: %q", tt.Texts())
	}
}

func TestTitleActionsAutoRevealAndPersistExpandedPreference(t *testing.T) {
	t.Setenv(golderhome.EnvHome, t.TempDir())
	a := testApp()
	a.display.ShowAllTitleActions = false
	tt := ui.NewTester(a.view, 1200, 800)
	for _, label := range []string{"Remote", "Files", "Git", "Computer Use", "Browser", "Terminal"} {
		if _, ok := tt.Find(label); ok {
			t.Fatalf("%s visible before use", label)
		}
	}
	a.applyEvent(appsession.Event{Kind: appsession.EventItemAdded, Item: &appsession.Item{ID: "browser-call", Kind: appsession.ItemTool, Tool: &appsession.ToolState{Name: "browser"}}})
	tt.Frame()
	if _, ok := tt.Find("Browser"); !ok {
		t.Fatal("agent browser call did not reveal Browser")
	}
	if _, ok := tt.Find("Terminal"); ok {
		t.Fatal("unrelated terminal was revealed")
	}
	if err := tt.Click("Expand toolbar"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	stored, err := appsession.LoadDisplaySettings()
	if err != nil || !stored.ShowAllTitleActions {
		t.Fatalf("expanded preference: %+v, %v", stored, err)
	}
	for _, label := range []string{"Remote", "Files", "Git", "Computer Use", "Browser", "Terminal"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("expanded toolbar missing %s", label)
		}
	}
	if err := tt.Click("Collapse toolbar"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.Find("Browser"); !ok {
		t.Fatal("used action was hidden on collapse")
	}
	stored, err = appsession.LoadDisplaySettings()
	if err != nil || stored.ShowAllTitleActions {
		t.Fatalf("collapsed preference: %+v, %v", stored, err)
	}
}

func TestTitleActionsFollowConversationSnapshots(t *testing.T) {
	a := testApp()
	a.display.ShowAllTitleActions = false
	a.applySnapshot(appsession.Snapshot{
		Status: appsession.Status{SessionID: "first"},
		Items: []appsession.Item{
			{ID: "read", Kind: appsession.ItemTool, Tool: &appsession.ToolState{Name: "read"}},
			{ID: "git", Kind: appsession.ItemTool, Tool: &appsession.ToolState{Name: "bash", Input: map[string]any{"command": "git status"}}},
			{ID: "terminal", Kind: appsession.ItemTool, Tool: &appsession.ToolState{Name: "terminal"}},
		},
	})
	for _, key := range []string{"files", "changes", "terminal"} {
		if !a.titleActionsUsed[key] {
			t.Fatalf("snapshot did not restore %s action", key)
		}
	}
	a.applySnapshot(appsession.Snapshot{Status: appsession.Status{SessionID: "second"}})
	if len(a.titleActionsUsed) != 0 {
		t.Fatalf("actions leaked into another session: %v", a.titleActionsUsed)
	}
}

func TestMarketMergesAndSortsAndShowsOnlySelectedDetails(t *testing.T) {
	a := testApp()
	a.marketPackages = []extensions.PackageView{
		{ID: "zeta", Name: "Zeta", Description: "Zeta details"},
		{ID: "alpha", Name: "Alpha", Description: "Alpha details", Installed: true},
	}
	a.extensionSources = []appsession.ExtensionSourceView{{Kind: "mcp", ID: "alpha"}, {Kind: "mcp", ID: "custom", State: "ready"}}
	entries := a.marketEntries()
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.key)
	}
	if !reflect.DeepEqual(keys, []string{"mcp:alpha", "mcp:custom", "mcp:zeta"}) {
		t.Fatalf("market entries = %v", keys)
	}
	tt := ui.NewTester(a.extensionsSettingsView, 1000, 1200)
	if tt.HasText("Alpha details") || tt.HasText("Zeta details") || tt.HasText("Trust: needs review · network: false · private state: false · executables: 0 · tools: 0") {
		t.Fatalf("details shown before selection: %q", tt.Texts())
	}
	if err := tt.Click("Details: Zeta"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Zeta details") || tt.HasText("Alpha details") {
		t.Fatalf("selected details = %q", tt.Texts())
	}
	if err := tt.Click("Details: Zeta"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("Zeta details") || a.marketSelected != "" {
		t.Fatalf("details did not collapse: %q", tt.Texts())
	}
	if err := tt.Click("Details: mcp:custom"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Edit") || a.marketSelected != "mcp:custom" {
		t.Fatalf("custom source controls missing: %q", tt.Texts())
	}
}
