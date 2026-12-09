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

// A long URL is split across lines by the renderer. Every fragment must carry
// the complete destination: linking only the first fragment opens a truncated
// URL, and leaving the continuation unlinked makes half the URL dead.
func TestLinkifyOSC8FromSourceLinksEveryWrappedFragment(t *testing.T) {
	target := "https://example.com/a/very/long/path/that/does/not/fit"
	src := "See " + target + "."
	rendered := "See https://example.com/a/very/long/path/that/does/\nnot/fit."
	got := linkifyOSC8FromSource(rendered, src)
	link := "\x1b]8;;" + target + "\x07"
	if strings.Count(got, link) != 2 {
		t.Fatalf("want both fragments to carry the complete destination, got %q", got)
	}
	if plain := ansi.Strip(got); plain != rendered {
		t.Fatalf("stripped = %q, want %q", plain, rendered)
	}
}

// A wrapped fragment ending before trailing punctuation keeps the punctuation
// outside the link, and a URL that fits inside the last line stops there.
func TestLinkifyOSC8FromSourceTrimsWrappedTail(t *testing.T) {
	target := "https://example.com/a/much/longer/path"
	rendered := "https://example.com/a/much/\nlonger/path."
	got := linkifyOSC8FromSource(rendered, "see "+target+".")
	if want := "\x1b]8;;" + target + "\x07longer/path\x1b]8;;\x07."; !strings.HasSuffix(got, want) {
		t.Fatalf("continuation tail = %q, want suffix %q", got, want)
	}
}

// A line that merely looks like the continuation of a URL cannot borrow one:
// the joined fragments must actually spell a source URL.
func TestLinkifyOSC8FromSourceRejectsInventedExtension(t *testing.T) {
	rendered := "see https://example.com/a\nb/not-the-same"
	got := linkifyOSC8FromSource(rendered, "see https://example.com/a/b")
	if strings.Contains(got, "\x1b]8;;") {
		t.Fatalf("invented a link from unrelated lines: %q", got)
	}
}

func TestLinkifyOSC8FromSourceDoesNotOpenTruncatedAddress(t *testing.T) {
	const src = "See https://example.com/long-path-with-more-text"
	const rendered = "See https://example.com/long-path…"
	if got := linkifyOSC8FromSource(rendered, src); got != rendered {
		t.Fatalf("linked an address missing from the source: %q", got)
	}
}

func TestLinkifyOSC8FromSourcePrefersCompleteLongerAddress(t *testing.T) {
	const short = "https://example.com/path"
	const target = short + "/more?q=1"
	rendered := short + "\n/more?q=1\n\n" + short + "."
	got := linkifyOSC8FromSource(rendered, target+"\n\n"+short)
	if strings.Count(got, "\x1b]8;;"+target+"\x07") != 2 || strings.Count(got, "\x1b]8;;"+short+"\x07") != 1 {
		t.Fatalf("wrong destinations for links with a common prefix: %q", got)
	}
}

func TestWrapWebTextPreservesOriginalLineBreak(t *testing.T) {
	const target = "https://example.com/path"
	got := wrapWebText(target+"\n/more?q=1", 40)
	if want := "\x1b]8;;" + target + "\x07" + target + "\x1b]8;;\x07\n/more?q=1"; got != want {
		t.Fatalf("separate source lines became one link: %q", got)
	}
}
