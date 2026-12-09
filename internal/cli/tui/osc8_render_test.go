package tui

import (
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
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

func TestWrappedURLCellTargets(t *testing.T) {
	const address = "https://example.com/alpha/beta/gamma/delta/some-very-long-file?q=hello%20world&x=1#heading"
	longAddress := "https://example.com/" + strings.Repeat("abcdefghij", 40) + "?q=hello%20world#heading"
	for _, tt := range []struct {
		name    string
		target  string
		width   int
		minRows int
		draw    func(string, int) string
	}{
		{"inline code", address, 45, 3, func(target string, w int) string { return renderStyledMarkdown("See `"+target+"` now.", w) }},
		{"quote", address, 20, 5, func(target string, w int) string { return renderStyledMarkdown("> See "+target, w) }},
		{"CJK and split scheme", address, 10, 10, func(target string, w int) string { return renderStyledMarkdown("看看："+target+"。", w) }},
		{"user prompt", address, 36, 3, func(target string, w int) string { return renderUserBlock(DefaultTheme(), target+".", w) }},
		{"tool result", address, 24, 4, func(target string, w int) string {
			return DefaultTheme().ToolBody.Render(wrapBodyLine("  └ ", target+".", w))
		}},
		{"long link", longAddress, 20, 20, func(target string, w int) string {
			return renderStyledMarkdown("[Details]("+target+")", w)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Decode each row independently, as when scrolling starts with a
			// continuation rather than the first row of the link.
			s := tt.draw(tt.target, tt.width)
			buf := uv.NewScreenBuffer(tt.width, 1)
			var linked strings.Builder
			rows := 0
			for y, line := range strings.Split(s, "\n") {
				uv.NewStyledString(line).Draw(buf, buf.Bounds())
				found := false
				for x := 0; x < tt.width; x++ {
					cell := buf.CellAt(x, 0)
					if cell == nil || cell.Link.URL == "" {
						continue
					}
					if cell.Link.URL != tt.target {
						t.Fatalf("cell (%d,%d) opens %q, want %q", x, y, cell.Link.URL, tt.target)
					}
					linked.WriteString(cell.Content)
					found = true
				}
				if found {
					rows++
				}
			}
			if rows < tt.minRows || linked.String() != tt.target {
				t.Fatalf("linked cells across %d rows spell %q, want %q across at least %d rows", rows, linked.String(), tt.target, tt.minRows)
			}
			t.Logf("full target on every link cell across %d rows", rows)
		})
	}
}
