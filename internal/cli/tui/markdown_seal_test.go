package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// TestSealANSILinesKeepsContinuationStyled pins the "second line went white"
// bug: glamour styles a paragraph as one SGR run, Hardwrap cuts that run at the
// column, and the continuation line then starts with no style at all. After
// sealing, the carried style must be re-opened at the start of the wrapped line
// and closed at its end, so an unindented continuation cannot fall back to the
// terminal default.
func TestSealANSILinesKeepsContinuationStyled(t *testing.T) {
	const color = "\x1b[38;5;252m"
	styled := color + strings.Repeat("word ", 20) + "\x1b[0m"
	wrapped := ansi.Hardwrap(styled, 24, false)
	lines := strings.Split(wrapped, "\n")
	if len(lines) < 2 {
		t.Fatalf("fixture did not wrap: %q", wrapped)
	}
	// The bug: the continuation line carries no SGR of its own.
	if strings.Contains(lines[1], color) {
		t.Fatalf("fixture already sealed, test would not catch the bug: %q", lines[1])
	}

	sealed := strings.Split(sealANSILines(wrapped), "\n")
	for i, line := range sealed {
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			continue
		}
		if !strings.Contains(line, color) {
			t.Errorf("line %d lost its color: %q", i, line)
		}
		if !strings.HasSuffix(line, ansi.ResetStyle) {
			t.Errorf("line %d is not closed with a reset: %q", i, line)
		}
	}
}

// TestSealANSILinesPreservesPlainText: sealing must not touch unstyled output
// (the non-terminal fallback path) and must not add escapes to blank lines.
func TestSealANSILinesPreservesPlainText(t *testing.T) {
	plain := "first line\nsecond line\n"
	if got := sealANSILines(plain); got != plain {
		t.Fatalf("plain text changed: %q -> %q", plain, got)
	}
	withBlank := "\x1b[1mbold\x1b[0m\n\nplain"
	got := sealANSILines(withBlank)
	lines := strings.Split(got, "\n")
	if lines[1] != "" {
		t.Errorf("blank line gained escapes: %q", lines[1])
	}
}

// TestRenderStyledMarkdownSealsEveryLine renders real Markdown through glamour
// and checks the property that matters for the transcript: no visible line may
// start without the style the previous line ended in, because the viewport
// slices lines individually when scrolling.
func TestRenderStyledMarkdownSealsEveryLine(t *testing.T) {
	src := "Here is a sentence with enough words that glamour has to wrap it at " +
		"a narrow width, and the continuation must keep the paragraph color."
	out := renderStyledMarkdown(src, 30)
	for i, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			continue
		}
		if !strings.Contains(line, "\x1b[") {
			t.Errorf("line %d has no styling: %q", i, line)
		}
	}
}

// renderUnsealed reproduces the pre-fix pipeline exactly: glamour render, trim,
// then raw ANSI-aware Hardwrap with no per-line sealing. It exists to prove the
// regression test is looking at the real bug rather than a synthetic string.
func renderUnsealed(t *testing.T, src string, width int) string {
	t.Helper()
	r := rendererFor(width)
	if r == nil {
		t.Fatal("no markdown renderer")
	}
	out, err := r.Render(src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return ansi.Hardwrap(strings.Trim(out, "\n"), width, false)
}

// cjkParagraph is the shape that actually reproduced "the second line went
// white". glamour's wrapping only breaks at spaces, and Chinese has none, so a
// whole paragraph is emitted as one unstyled-run line; our ANSI-aware Hardwrap
// then cuts it, and every cut row after the first carries no SGR at all. English
// prose hides the bug because glamour wraps it itself and re-emits the style on
// every row.
const cjkParagraph = "这是一段中文正文，用来测试换行之后第二行是否会掉色。" +
	"如果这行文字很长，它会被硬换行到下一行，而下一行没有缩进。"

// unindentedUnstyled counts visible rows that start at column zero and carry no
// SGR of their own — the exact symptom reported: rows without an indent lose
// their color while indented rows look fine.
func unindentedUnstyled(out string) int {
	bad := 0
	for _, line := range strings.Split(out, "\n") {
		plain := ansi.Strip(line)
		if strings.TrimSpace(plain) == "" || strings.HasPrefix(plain, " ") {
			continue
		}
		if !strings.HasPrefix(line, "\x1b[") {
			bad++
		}
	}
	return bad
}

// TestUnsealedWrapLosesContinuationStyle is the regression test for "the second
// line went white": it asserts the OLD pipeline really produced unindented rows
// with no SGR at all, so the sealed pipeline's zero is meaningful.
func TestUnsealedWrapLosesContinuationStyle(t *testing.T) {
	lost := false
	for width := 16; width <= 60 && !lost; width++ {
		if unindentedUnstyled(renderUnsealed(t, cjkParagraph, width)) > 0 {
			lost = true
		}
	}
	if !lost {
		t.Fatal("old pipeline did not reproduce the bug; the seal step may not be the fix")
	}
	for width := 16; width <= 60; width++ {
		if n := unindentedUnstyled(renderStyledMarkdown(cjkParagraph, width)); n > 0 {
			t.Fatalf("width %d: %d unindented rows still lost their color", width, n)
		}
	}
}
