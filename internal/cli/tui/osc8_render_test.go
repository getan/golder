package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// A URL longer than the content width is rendered across several lines. Every
// line's fragment must carry the complete destination so a terminal click on
// any of them opens the whole URL.
func TestHardwrappedMarkdownURLLinksEveryLine(t *testing.T) {
	target := "https://example.com/" + strings.Repeat("a", 80)
	src := "See " + target + " for details."
	r := rendererFor(40)
	if r == nil {
		t.Fatal("no renderer")
	}
	out, err := r.Render(src)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := ansi.Hardwrap(strings.Trim(out, "\n"), 40, false)
	got := linkifyOSC8FromSource(wrapped, src)
	lines := strings.Split(got, "\n")
	if len(lines) < 2 {
		t.Fatalf("URL was not wrapped: %q", got)
	}
	link := "\x1b]8;;" + target + "\x07"
	hits := 0
	for _, line := range lines {
		if strings.Contains(line, link) {
			hits++
		}
	}
	if hits < 2 {
		t.Fatalf("wrapped URL linked on %d lines, want every line carry the complete destination: %q", hits, got)
	}
}

// A very long URL may span many rendered lines. The line cap that used to guard
// the join would leave the tail unlinked, so every fragment line is checked.
func TestHardwrappedVeryLongMarkdownURLLinksEveryLine(t *testing.T) {
	target := "https://example.com/" + strings.Repeat("a", 400)
	src := "See " + target + " for details."
	r := rendererFor(40)
	if r == nil {
		t.Fatal("no renderer")
	}
	out, err := r.Render(src)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := ansi.Hardwrap(strings.Trim(out, "\n"), 40, false)
	got := linkifyOSC8FromSource(wrapped, src)
	link := "\x1b]8;;" + target + "\x07"
	checked := 0
	for _, line := range strings.Split(got, "\n") {
		plain := strings.TrimSpace(ansi.Strip(line))
		if plain == "" || !(strings.Contains(plain, "http") || strings.Contains(plain, "aaaaaaaaaa")) {
			continue
		}
		checked++
		if !strings.Contains(line, link) {
			t.Fatalf("URL fragment line lacks the complete destination: %q", line)
		}
	}
	if checked < 5 {
		t.Fatalf("checked %d URL lines, want the URL to span several lines: %q", checked, got)
	}
}
