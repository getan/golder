package mygoui

import (
	"fmt"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/getan/golder/gui/appsession"
)

// Preserve MyGo's incremental tokenizer, code copying and streaming. A stable
// CodeColors pointer keeps its unchanged code chunks cached between frames.
func (a *App) transcriptTheme(t *ui.Theme) *markdown.Theme {
	if a.mdTheme != nil && a.mdBase == *t {
		return a.mdTheme
	}
	th := markdown.DefaultTheme(t)
	th.Code = ui.Hex("#087981")
	if t.Dark {
		th.Code = ui.Hex("#6bd4df")
	}
	th.CodeBackground = th.Code.Alpha(.09)
	style := transcriptStyle(t.Dark)
	for kind, token := range map[editor.TokenKind]chroma.TokenType{
		editor.TokenKeyword: chroma.Keyword, editor.TokenOperator: chroma.Operator,
		editor.TokenFunction: chroma.NameFunction, editor.TokenType: chroma.KeywordType,
		editor.TokenString: chroma.LiteralString, editor.TokenEscape: chroma.LiteralStringEscape,
		editor.TokenComment: chroma.Comment, editor.TokenNumber: chroma.LiteralNumber,
		editor.TokenConstant: chroma.NameConstant, editor.TokenTag: chroma.NameTag,
		editor.TokenAttribute: chroma.NameAttribute, editor.TokenProperty: chroma.NameProperty,
		editor.TokenInserted: chroma.GenericInserted, editor.TokenDeleted: chroma.GenericDeleted,
	} {
		entry := style.Get(token)
		if col := entry.Colour; col.IsSet() {
			th.CodeColors.Tokens[kind] = editor.TokenStyle{Color: ui.RGB(col.Red(), col.Green(), col.Blue()), Italic: entry.Italic == chroma.Yes, Bold: entry.Bold == chroma.Yes}
		}
	}
	a.mdTheme, a.mdBase = th, *t
	return th
}

// Chroma leaves external commands and flags in plain text. Color only those
// runs; a quoted pipe or a flag inside a string is not shell syntax.
func shellWords(out []ui.Span, plain ui.Span, command, dark bool) ([]ui.Span, bool) {
	blue, flag := ui.RGB(30, 102, 245), ui.RGB(230, 69, 83)
	if dark {
		blue, flag = ui.RGB(137, 180, 250), ui.RGB(235, 160, 172)
	}
	for text := plain.Text; text != ""; {
		i := strings.IndexAny(text, " \t\n|;&()")
		if i < 0 {
			i = len(text)
		}
		span := plain
		if i == 0 {
			if strings.ContainsRune("\n|;&(", rune(text[0])) {
				command = true
			}
			i = 1
		} else if word := text[:i]; len(word) > 1 && word[0] == '-' && word != "--" {
			span.Color, span.Italic = flag, true
		} else if command && !strings.Contains(word, "=") {
			span.Color, command = blue, false
		}
		span.Text, text = text[:i], text[i:]
		out = append(out, span)
	}
	return out, command
}

func todoStats(text string) (done, total, active int) {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "[x]") || strings.HasPrefix(trimmed, "[X]"):
			done++
			total++
		case strings.HasPrefix(trimmed, "[~]"):
			active++
			total++
		case strings.HasPrefix(trimmed, "[ ]"):
			total++
		}
	}
	return done, total, active
}

type todoEntry struct {
	status string
	text   string
}

func todoEntries(output string) []todoEntry {
	var entries []todoEntry
	for _, line := range strings.Split(truncate(output, 12000), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Todos:") {
			continue
		}
		if len(trimmed) >= 3 && trimmed[0] == '[' && trimmed[2] == ']' {
			status := strings.ToLower(trimmed[1:2])
			if status == "x" || status == "~" || status == " " {
				entries = append(entries, todoEntry{status: status, text: strings.TrimSpace(trimmed[3:])})
				continue
			}
		}
		if strings.HasPrefix(trimmed, "(") && strings.HasSuffix(trimmed, " completed)") {
			continue
		}
		if len(entries) > 0 {
			entries[len(entries)-1].text += "\n" + trimmed
		} else {
			entries = append(entries, todoEntry{text: trimmed})
		}
	}
	return entries
}

var todoPendingIcon = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5" fill="none" stroke="currentColor" stroke-width="1.8"/></svg>`))
var todoActiveIcon = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5" fill="none" stroke="currentColor" stroke-width="1.8" opacity=".3"/><path d="M12 3.5a8.5 8.5 0 0 1 8.5 8.5" fill="none" stroke="currentColor" stroke-width="2.3" stroke-linecap="round"/></svg>`))
var todoDoneIcon = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5" fill="none" stroke="currentColor" stroke-width="1.8"/><path d="m8 12 2.7 2.7L16.5 9" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg>`))

// A quiet checklist, inspired by the compact Codex plan dropdown: the status
// lives in the icon, while the task text remains easy to scan and select.
func renderTodoCard(c *ui.Context, output string, t *ui.Theme) {
	done, total, _ := todoStats(output)
	entries := todoEntries(output)
	ui.Column(c.Key("todo-plan")).Padding(12, 14).Gap(10).Radius(10).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Plan").FontSize(12.5).FontWeight(600).Grow(1)
			ui.Text(c, fmt.Sprintf("%d / %d completed", done, total)).FontSize(11).TextColor(t.TextMuted)
		})
		if len(entries) == 0 {
			ui.Text(c, "No tasks").FontSize(12).TextColor(t.TextMuted)
		}
		for _, entry := range entries {
			icon, iconColor, textColor, label := todoPendingIcon, t.TextMuted, t.Text, "Pending"
			switch entry.status {
			case "x":
				icon, textColor, label = todoDoneIcon, t.TextMuted, "Completed"
			case "~":
				icon, iconColor, label = todoActiveIcon, t.Accent, "In progress"
			}
			ui.Row(c).Gap(9).AlignItems(ui.Start).Children(func() {
				ui.Icon(c, icon).Size(16, 16).TextColor(iconColor).Label(label)
				ui.Text(c, entry.text).FontSize(12.5).TextColor(textColor).Grow(1).Selectable().Wrap()
			})
		}
	})
}

// Keep only the current label on the mounted disclosure. Reassembling the
// spans of every visible command on every streamed token dominates allocations.
type commandLabel struct {
	head           string
	accent, status ui.Color
	dark           bool
	spans          []ui.Span
}

func toolDisclosure(c *ui.Context, it appsession.Item, base, head string, open *bool, body func()) {
	t := c.Theme()
	st := it.Tool
	prefix := st.Name + " · "
	end := strings.LastIndex(base, " · ")
	if (st.Name != "bash" && st.Name != "shell") || end <= len(prefix) || !strings.HasPrefix(base, prefix) {
		ui.Collapsible(c.Key(it.ID), head, open, body)
		return
	}
	ui.Column(c.Key(it.ID)).Shrink(0).Children(func() {
		parts := ui.CollapsibleBase(c, open)
		trigger := parts.Trigger.AlignSelf(ui.Start).AlignItems(ui.Center).Gap(t.Space(1)).Padding(t.Space(1), 0).PaddingStart(t.Space(.5)).PaddingEnd(t.Space(2)).Radius(t.Radius).Label(head)
		if trigger.Hovered() {
			trigger.Background(t.SurfaceHover)
		}
		trigger.Children(func() {
			ui.Text(c, "›").Width(t.Space(4)).TextAlign(ui.Center).TextColor(t.TextMuted).Rotate(90 * parts.Progress())
			status := t.TextMuted
			if it.Failed || st.Error {
				status = t.Danger
			} else if st.Running {
				status = t.Accent
			}
			label := ui.Local(trigger, "command-label", func() commandLabel { return commandLabel{} })
			if label.head != head || label.dark != t.Dark || label.accent != t.Accent || label.status != status {
				spans := make([]ui.Span, 3)
				spans[0] = ui.Span{Text: prefix, Color: t.Text, Weight: 600}
				spans[1] = ui.Span{Text: base[len(prefix):end], Color: t.Text}
				spans[2] = ui.Span{Text: head[end:], Color: status}
				*label = commandLabel{head: head, accent: t.Accent, status: status, dark: t.Dark, spans: spans}
			}
			ui.RichText(c, label.spans...).SingleLine().Ellipsis("…")
		})
		if panel := parts.Panel(body); panel.Valid() {
			panel.Padding(t.Space(1), 0).PaddingStart(t.Space(5.5)).Gap(t.Space(2))
		}
	})
}
