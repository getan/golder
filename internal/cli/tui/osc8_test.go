package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/cli/ui"
)

func TestLinkifyOSC8WrapsCompleteWebURL(t *testing.T) {
	input := "See https://example.com/a."
	got := linkifyOSC8(input)
	want := "See \x1b]8;;https://example.com/a\x07https://example.com/a\x1b]8;;\x07."
	if got != want {
		t.Fatalf("linkified = %q, want %q", got, want)
	}
	if plain := ansi.Strip(got); plain != input {
		t.Fatalf("stripped = %q, want %q", plain, input)
	}
	if ui.Width(got) != ui.Width(input) {
		t.Fatalf("OSC 8 changed display width: %d vs %d", ui.Width(got), ui.Width(input))
	}
}

func TestLinkifyOSC8PreservesSGRAndRejectsNonWeb(t *testing.T) {
	input := "\x1b[36mhttps://example.com/a\x1b[0m"
	got := linkifyOSC8(input)
	if !strings.Contains(got, "\x1b]8;;https://example.com/a\x07") || !strings.Contains(got, "\x1b[36m") {
		t.Fatalf("styled URL lost its link or color: %q", got)
	}
	if plain := ansi.Strip(got); plain != "https://example.com/a" {
		t.Fatalf("stripped styled URL = %q", plain)
	}
	for _, input := range []string{"mailto:a@example.com", "javascript:alert(1)", "file:///tmp/x", "https://"} {
		if out := linkifyOSC8(input); strings.Contains(out, "\x1b]8;;") {
			t.Fatalf("annotated unsupported destination %q: %q", input, out)
		}
	}
}

func TestLinkifyOSC8KeepsBalancedParentheses(t *testing.T) {
	input := "See https://en.wikipedia.org/wiki/Function_(mathematics)."
	got := linkifyOSC8(input)
	if !strings.Contains(got, "\x1b]8;;https://en.wikipedia.org/wiki/Function_(mathematics)\x07") {
		t.Fatalf("balanced URL was truncated: %q", got)
	}
	if !strings.HasSuffix(got, "\x07.") {
		t.Fatalf("trailing punctuation was lost: %q", got)
	}
}

func TestLinkifyOSC8AnnotatesEachLineIndependently(t *testing.T) {
	input := "first https://a.example/x.\nsecond http://b.example/y."
	got := linkifyOSC8(input)
	if strings.Count(got, "\x1b]8;;") != 4 {
		t.Fatalf("expected two links (four OSC 8 markers), got %q", got)
	}
	if !strings.Contains(got, "\x1b]8;;https://a.example/x\x07") || !strings.Contains(got, "\x1b]8;;http://b.example/y\x07") {
		t.Fatalf("links missing: %q", got)
	}
}

func TestLinkifyOSC8LeavesWrapFragmentUnlinked(t *testing.T) {
	input := "https://example.com/a/very/long/path\nthat/was/wrapped"
	if got := linkifyOSC8(input); strings.Contains(got, "\x1b]8;;") {
		t.Fatalf("linked a hard-wrap fragment: %q", got)
	}
}

func TestLinkifyOSC8LinksURLBeforeBlankLine(t *testing.T) {
	input := "https://example.com/a\n\nnext paragraph"
	got := linkifyOSC8(input)
	if !strings.Contains(got, "\x1b]8;;https://example.com/a\x07") {
		t.Fatalf("complete URL before a blank line was not linked: %q", got)
	}
}
