package tui

import (
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// This file implements the prompt input field of the full-screen TUI (US-007,
// FR-11/13/14). It wraps charm.land/bubbles/v2/textarea into a small `input`
// component so the model can embed a real multi-line editor instead of the
// throwaway string buffer the skeleton shipped with.
//
// Why textarea rather than a hand-rolled buffer: textarea edits by grapheme /
// rune, so CJK and emoji are inserted and deleted whole. This is exactly the
// class of bug the old REPL input had — it keyed on byte length (len==1) and
// silently dropped the trailing bytes of every multi-byte rune. We deliberately
// delegate all character handling to textarea and never touch bytes ourselves.
//
// Shift+Enter inserts a newline so the editor is a true multi-line composer;
// plain Enter submits (intercepted by the model, never reaching textarea). The
// default InsertNewline binding (Enter) is therefore rebound to Shift+Enter. See
// model.handleKey.

// maxInputRows caps how tall the editor grows as the user adds lines. Past this
// the buffer keeps growing but textarea scrolls its own viewport, so the shell's
// row accounting stays bounded and the transcript never collapses to nothing.
const maxInputRows = 6

// maxInputLines is the content cap, deliberately far above the visible height.
// textarea's legacy content check treats MaxHeight as BOTH the display height
// and the maximum logical line count when MaxContentHeight is unset, so a
// 6-row composer used to stop accepting a newline on its 7th line. Setting
// MaxContentHeight decouples the two: the box stays six rows tall and scrolls,
// while the buffer keeps growing (10000 visual lines, matching textarea's own
// internal ceiling).
const maxInputLines = 10000

// input is the prompt editor. It embeds a textarea.Model and exposes just the
// surface the root model needs: value/clear, focus/blur (input is blurred while
// a run is in flight so keystrokes never corrupt an in-flight prompt), a width
// setter driven by tea.WindowSizeMsg, and a render string for View.
type input struct {
	ta textarea.Model
	// width is the full editor width (terminal columns) last set via SetWidth. It
	// is the span of the top/bottom rules drawn around the editor (Claude-Code
	// style), kept separately because textarea's own Width() reports only the
	// inner text area (prompt column excluded).
	width int
}

// newInput builds a focused editor. It starts one row tall and grows with the
// buffer (up to maxInputRows) as the user inserts newlines with Enter. The
// buffer itself is unbounded; beyond maxInputRows textarea scrolls internally.
func newInput() input {
	ta := textarea.New()
	// The "> " prompt belongs to the first line only; continuation lines align
	// under the text with a two-space gutter. textarea's static Prompt field is
	// printed on every line, so use the dynamic prompt hook instead: it is
	// consulted per display line (LineNumber is the absolute rendered line, so
	// the prompt stays off continuation and soft-wrapped lines even while
	// scrolling), and its width pads the gutter for an aligned left edge.
	ta.SetPromptFunc(2, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return "> "
		}
		return ""
	})
	newlineHint := "shift+enter"
	ta.Placeholder = "Type a message… (Enter to send, Shift+Enter or Ctrl+J for newline)"
	if isSSHSession() {
		// SSH filters keyboard mode switches, so Shift+Enter may arrive as Enter.
		newlineHint = "ctrl+j"
		ta.Placeholder = "Type a message… (Enter to send, Ctrl+J for newline)"
	}
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	// Let the textarea own its own height: DynamicHeight grows/shrinks it to the
	// content between MinHeight (1) and MaxHeight (maxInputRows), and — critically
	// — fixes the viewport scroll offset in the same pass. Doing it manually (an
	// after-the-fact SetHeight in syncHeight) left a stale scroll offset: inserting
	// a newline scrolled the cursor into view while the editor was still 1 row
	// tall, pushing the first line off the top, and the later SetHeight never
	// scrolled it back — so a two-line buffer rendered as two blank lines.
	ta.MinHeight = 1
	ta.MaxHeight = maxInputRows
	ta.MaxContentHeight = maxInputLines
	ta.DynamicHeight = true
	// textarea.New starts at defaultHeight (6). DynamicHeight only recomputes on
	// edits, so pin the empty editor to one row up front — otherwise the shell
	// would reserve six rows before the user has typed anything.
	ta.SetHeight(1)
	// Rebind InsertNewline from its default (Enter) to the newline keys, since
	// plain Enter is the model's submit key (handleKey intercepts it before
	// textarea sees it). Shift+Enter is the primary local binding: Bubble
	// Tea v2 already enables the Kitty keyboard protocol's disambiguate flag
	// (flag 1) on every View, so capable terminals (kitty, ghostty, wezterm,
	// recent iTerm2) report Shift+Enter as a distinct CSI-u sequence rather than
	// a bare CR. Crucially this is flag 1, NOT flag 8 (ReportAllKeysAsEscapeCodes)
	// — flag 8 broke IME / CJK input because it strips associated text, whereas
	// flag 1 only disambiguates special keys and leaves text entry untouched.
	// On terminals without the protocol (macOS Terminal.app, tmux by default)
	// Shift+Enter arrives byte-identical to Enter and would submit, so Ctrl+J (a
	// literal LF, always distinct from Enter's CR) and Alt+Enter (ESC-prefixed,
	// always distinct) are kept as fallbacks. All three split the line at the cursor.
	ta.KeyMap.InsertNewline = key.NewBinding(
		key.WithKeys("shift+enter", "ctrl+j", "alt+enter"),
		key.WithHelp(newlineHint, "insert newline"),
	)
	// Use the REAL cursor (reported via tea.View.Cursor by the model): the
	// virtual cursor only draws a fake block into the string while the real
	// terminal cursor stays parked, leaving the IME candidate window with no
	// anchor — it pops up at the wrong place. A real cursor at the caret is
	// what the IME follows.
	ta.SetVirtualCursor(false)
	// Drop the default cursor-line background highlight so the composer is framed
	// only by the top/bottom rules (see View), matching Claude Code — no fill.
	styles := ta.Styles()
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Blurred.CursorLine = lipgloss.NewStyle()
	ta.SetStyles(styles)
	ta.Focus()
	return input{ta: ta}
}

// Update forwards a message (typically a key press) to the underlying textarea
// and returns the updated component. The model calls this only for keys it does
// not intercept itself (submit / interrupt / quit), so textarea sees ordinary
// editing keys — including Enter (newline) and CJK / emoji runes, which it
// inserts whole. Height is owned by textarea's DynamicHeight (see newInput), so
// there is nothing to re-sync here.
func (in input) Update(msg tea.Msg) (input, tea.Cmd) {
	var cmd tea.Cmd
	in.ta, cmd = in.ta.Update(msg)
	return in, cmd
}

// Height reports the current visible row count of the editor so the model can
// reserve that many rows in its View layout. It includes the two rule rows (top
// and bottom) drawn around the textarea.
func (in input) Height() int { return in.ta.Height() + 2 }

// Value returns the current buffer contents, including any embedded newlines.
func (in input) Value() string { return in.ta.Value() }

// SetValue replaces the buffer contents and moves the cursor to the end. It is
// used by slash autocomplete (Tab) to complete the buffer to the chosen command.
func (in *input) SetValue(s string) {
	in.ta.SetValue(s)
}

// SetValueCursor replaces the buffer and parks the caret at byteOffset (a byte
// index into s). SetValue leaves the caret at the end, which is right for
// completing a slash command but wrong for replacing an @token in the middle of
// a draft.
func (in *input) SetValueCursor(s string, byteOffset int) {
	if byteOffset < 0 {
		byteOffset = 0
	}
	if byteOffset > len(s) {
		byteOffset = len(s)
	}
	for byteOffset > 0 && byteOffset < len(s) && !utf8.RuneStart(s[byteOffset]) {
		byteOffset--
	}
	in.ta.SetValue(s)
	line := strings.Count(s[:byteOffset], "\n")
	lineStart := strings.LastIndex(s[:byteOffset], "\n") + 1
	col := utf8.RuneCountInString(s[lineStart:byteOffset])
	lastLine := strings.Count(s, "\n")
	for i := lastLine; i > line; i-- {
		in.ta.CursorUp()
	}
	in.ta.SetCursorColumn(col)
}

// Clear empties the buffer and resets the cursor to the start.
func (in *input) Clear() {
	in.ta.Reset()
}

// Focus enables editing and returns the cursor-blink Cmd.
func (in *input) Focus() tea.Cmd { return in.ta.Focus() }

// Blur disables editing (used while a run is in flight).
func (in *input) Blur() { in.ta.Blur() }

// Focused reports whether the editor currently accepts input.
func (in input) Focused() bool { return in.ta.Focused() }

// Line reports the zero-based index of the line the cursor is on, and LineCount
// the total number of lines in the buffer. The model uses them to decide whether
// ↑/↓ should walk the prompt history (caret on the first / last line) or move the
// caret within a multi-line draft.
func (in input) Line() int      { return in.ta.Line() }
func (in input) LineCount() int { return in.ta.LineCount() }

// Column reports the caret's rune index within its logical line. It is a RUNE
// index, not a display column (textarea clamps it to len(line's runes)), which
// is what makes it usable for offset arithmetic: a caller can reconstruct the
// caret's byte offset in the buffer without redoing the editor's wrapping.
func (in input) Column() int { return in.ta.Column() }

// CursorByte reports the caret as a byte offset into Value. textarea exposes
// logical (line, rune-column) coordinates; the @ completion code needs byte
// ranges so it can replace exactly the active token without disturbing text
// before or after it.
func (in input) CursorByte() int {
	value := in.ta.Value()
	row, col := in.ta.Line(), in.ta.Column()
	if row < 0 {
		row = 0
	}
	lines := strings.Split(value, "\n")
	if row >= len(lines) {
		return len(value)
	}
	offset := 0
	for i := 0; i < row; i++ {
		offset += len(lines[i]) + 1
	}
	runes := []rune(lines[row])
	if col < 0 {
		col = 0
	}
	if col > len(runes) {
		col = len(runes)
	}
	offset += len(string(runes[:col]))
	if offset > len(value) {
		return len(value)
	}
	return offset
}

// SetWidth resizes the editor to the terminal width so wrapping and the prompt
// column line up with the rest of the shell.
func (in *input) SetWidth(w int) {
	if w < 0 {
		w = 0
	}
	in.width = w
	in.ta.SetWidth(w)
}

// Cursor reports the caret in textarea-local coordinates (nil when blurred).
// The model offsets it past the rows above the editor and attaches it to the
// frame View so the terminal parks the real cursor on the caret — the anchor
// the IME candidate window follows. The wrapper adds one top rule row, hence
// the +1; it has no side borders/padding, so X is already frame-correct.
func (in input) Cursor() *tea.Cursor {
	c := in.ta.Cursor()
	if c == nil {
		return nil
	}
	c.Position.Y++
	return c
}

// View renders the editor to a string for embedding in the model's View. The
// textarea is framed with a top and bottom rule (no side borders) in the muted
// gray, mirroring Claude Code's composer — a pair of horizontal lines rather
// than a background fill. The rules span the full editor width.
func (in input) View() string { return in.ViewWith(nil) }

// ViewWith renders the editor like View, with extra rows appended INSIDE the
// frame: the paste preview lives between the draft and the bottom rule, so it
// reads as part of the input box rather than as a panel above it. The rows are
// pre-formatted by the caller (the model owns the paste state and the row
// budget), and it passes the same slice to Height accounting, so the two cannot
// disagree.
func (in input) ViewWith(extra []string) string {
	content := in.ta.View()
	if len(extra) > 0 {
		content += "\n" + strings.Join(extra, "\n")
	}
	style := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder(), true, false, true, false).
		BorderForeground(lipgloss.Color(colorGray))
	if in.width > 0 {
		style = style.Width(in.width)
	}
	return style.Render(content)
}
