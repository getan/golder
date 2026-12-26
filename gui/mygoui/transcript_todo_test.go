package mygoui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/getan/golder/gui/appsession"
)

func TestTodoCardRendersPlanStatesAndMultilineTasks(t *testing.T) {
	output := "Todos:\n  [x] Investigate\n  [~] Implement\nsecond line\n  [ ] Verify (tests completed)\n(1/3 completed)"
	want := []todoEntry{{status: "x", text: "Investigate"}, {status: "~", text: "Implement\nsecond line"}, {status: " ", text: "Verify (tests completed)"}}
	if got := todoEntries(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %#v, want %#v", got, want)
	}
	for _, dark := range []bool{false, true} {
		tt := ui.NewTester(func(c *ui.Context) { renderTodoCard(c, output, c.Theme()) }, 600, 300)
		tt.SetDark(dark)
		for _, text := range []string{"Plan", "1 / 3 completed", "Investigate", "Implement\nsecond line", "Verify (tests completed)"} {
			if !tt.HasText(text) {
				t.Fatalf("dark=%t: missing %q in %q", dark, text, tt.Texts())
			}
		}
		for _, label := range []string{"Completed", "In progress", "Pending"} {
			if _, ok := tt.Find(label); !ok {
				t.Fatalf("dark=%t: missing status %q", dark, label)
			}
		}
	}
}

func TestTranscriptCtrlLFindsNewestPlan(t *testing.T) {
	for _, focus := range []string{"composer", "none"} {
		t.Run(focus, func(t *testing.T) {
			a := coldBashApp()
			a.draft = "keep my draft"
			for _, i := range []int{12, 90} {
				a.items[i] = exploreTestTool(a.items[i].ID, "todo", nil, "Todos:\n  [~] work on "+a.items[i].ID+"\n(0/1 completed)")
			}
			tt := ui.NewTester(a.view, 1200, 600)
			if focus == "composer" {
				if err := tt.Click("Message input"); err != nil {
					t.Fatal(err)
				}
			}
			tt.Key(ui.Ctrl, ui.KeyL)
			tt.Advance(300 * time.Millisecond)
			tt.Frame()
			if a.list.follow || !a.toolOpen["bash-090"] || a.toolOpen["bash-012"] || !tt.HasText("work on bash-090") || a.draft != "keep my draft" {
				t.Fatalf("wrong plan, follow or draft: %v %q %q", a.list.follow, a.draft, tt.Texts())
			}
			pos := func() float32 {
				i := a.list.index["bash-090"]
				return float32(a.list.prefix(i)+transcriptPadding+a.list.height["bash-090"]/2) - a.list.scroll.Y
			}
			mid := (float32(a.list.prefix(len(a.list.keys))+2*transcriptPadding-transcriptRowGap) - a.list.scroll.MaxY) / 2
			if abs32(pos()-mid) > 3 {
				t.Fatalf("plan center %v, viewport center %v", pos(), mid)
			}
			item := appsession.Item{ID: "stream", Kind: appsession.ItemAssistant, Text: "new output"}
			a.applyEvent(appsession.Event{Kind: appsession.EventItemAdded, Item: &item})
			tt.Frame()
			if a.list.follow || abs32(pos()-mid) > 3 {
				t.Fatalf("stream moved the plan: %v", pos())
			}
			tt.Key(ui.Ctrl, ui.KeyE)
			tt.Frame()
			if !a.list.follow || !tt.HasText("new output") {
				t.Fatal("Ctrl+E failed to restore the live tail")
			}
		})
	}
}

func TestTranscriptCtrlLNoPlanOrSettings(t *testing.T) {
	a := coldBashApp()
	tt := ui.NewTester(a.view, 1200, 600)
	tt.Key(ui.Ctrl, ui.KeyL)
	if !a.list.follow || a.focusLatestTodo() {
		t.Fatal("no plan should leave follow untouched")
	}
	a.items[10] = exploreTestTool(a.items[10].ID, "todo", nil, "Todos: (no tasks)")
	a.transcriptRowsDirty = true
	a.settingsOpen = true
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyL)
	if !a.list.follow || a.toolOpen["bash-010"] {
		t.Fatal("Ctrl+L jumped behind Settings")
	}
}

func TestTranscriptSyntaxTokensAndSource(t *testing.T) {
	a := testApp()
	for _, theme := range []*ui.Theme{ui.LightTheme(), ui.DarkTheme()} {
		md := a.transcriptTheme(theme)
		colors := map[ui.Color]bool{}
		for _, kind := range []editor.TokenKind{editor.TokenKeyword, editor.TokenString, editor.TokenComment, editor.TokenNumber} {
			colors[md.CodeColors.TokenColor(kind)] = true
		}
		if len(colors) < 4 || a.transcriptTheme(theme) != md {
			t.Fatalf("code lost token colors or stable style: %v", colors)
		}
		cmd := `grep -n 'a|b' main.go | head -5`
		spans := syntaxTokens("bash", cmd, theme.Dark)
		if spanText(spans) != cmd {
			t.Fatalf("command text changed: %q", spanText(spans))
		}
		var flags, commands int
		for _, span := range spans {
			if span.Italic && strings.HasPrefix(span.Text, "-") {
				flags++
			}
			if (span.Text == "grep" || span.Text == "head") && span.Color.A != 0 {
				commands++
			}
		}
		if commands != 2 || flags != 2 {
			t.Fatalf("commands=%d flags=%d", commands, flags)
		}
	}
}
