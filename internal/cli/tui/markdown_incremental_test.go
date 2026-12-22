package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestMarkdownSourceBlocksCoverTopLevelMarkdown(t *testing.T) {
	src := "## Heading\n\nParagraph `code`.\n\n```go\nfunc f() {}\n```\n\n- one\n- two\n\n" +
		"| A | B |\n|---|---|\n| 1 | 2 |\n\n---\n\n> quote\n\nTitle\n=====\n\nLast.\n"
	blocks, ok := markdownSourceBlocks(src)
	if !ok {
		t.Fatal("markdownSourceBlocks rejected valid document")
	}
	joined := strings.Join(blocks, "\n")
	for _, want := range []string{"## Heading", "Paragraph `code`.", "```go\nfunc f() {}\n```", "- one\n- two", "| A | B |\n|---|---|\n| 1 | 2 |", "---", "> quote", "Title\n=====", "Last."} {
		if !strings.Contains(joined, want) {
			t.Errorf("block sources miss %q:\n%s", want, joined)
		}
	}
}

func TestRenderMarkdownIncrementalReusesStableBlocks(t *testing.T) {
	base := "## Heading\n\nParagraph one with `code` and enough words to exercise the incremental renderer.\n\n```go\nfunc f() {}\n```\n\n- one\n- two\n"
	renderCount := 0
	render := func(src string, width int) string {
		renderCount++
		return renderStyledMarkdown(src, width)
	}
	_, cache, ok := renderMarkdownIncrementalWith(base, 60, nil, render)
	if !ok {
		t.Fatal("initial incremental render fell back")
	}
	if renderCount != 4 {
		t.Fatalf("initial block renders = %d, want 4", renderCount)
	}
	renderCount = 0
	next := base + "\nLast paragraph.\n"
	got, cache, ok := renderMarkdownIncrementalWith(next, 60, cache, render)
	if !ok {
		t.Fatal("second incremental render fell back")
	}
	if renderCount != 1 {
		t.Fatalf("incremental render re-rendered %d blocks, want only the new tail", renderCount)
	}

	// Nonblank lines and blank-line placement must match the whole-document
	// renderer; only invisible padding on blank rows is normalized.
	whole := renderStyledMarkdown(next, 60)
	gotLines := strings.Split(ansi.Strip(got), "\n")
	wholeLines := strings.Split(ansi.Strip(whole), "\n")
	if len(gotLines) != len(wholeLines) {
		t.Fatalf("incremental line count = %d, want %d", len(gotLines), len(wholeLines))
	}
	for i := range gotLines {
		if strings.TrimRight(gotLines[i], " ") != strings.TrimRight(wholeLines[i], " ") {
			t.Fatalf("line %d differs: incremental %q, whole %q", i, gotLines[i], wholeLines[i])
		}
	}
}

func TestMarkdownIncrementalFallsBackOnCrossBlockReferences(t *testing.T) {
	src := "[ref]: https://example.test\n\nSee [ref].\n"
	rendered := 0
	_, _, ok := renderMarkdownIncrementalWith(src, 60, nil, func(s string, _ int) string {
		rendered++
		return s
	})
	if ok || rendered != 0 {
		t.Fatal("reference-definition documents must fall back to whole-document rendering")
	}
}

func TestMarkdownIncrementalVisibleOutputMatchesWholeDocument(t *testing.T) {
	cases := []string{
		"First paragraph with several words for wrapping.\n\nSecond paragraph with more words to wrap safely.\n\nThird paragraph at the end.\n",
		"# Heading one\n\nText under first heading which should remain visible.\n\n## Heading two\n\nText under second heading.\n",
		"Introductory paragraph before a list that has nested content.\n\n- first\n  - nested\n- second\n\nThe concluding paragraph.\n",
		"A paragraph followed by an empty fenced code block, then more text.\n\n```go\n```\n\nA paragraph after the code block.\n",
		"A paragraph before the table to give the renderer enough text.\n\n| Column | Value |\n| --- | --- |\n| one | two |\n\nThe last paragraph.\n",
	}
	for i, src := range cases {
		for _, width := range []int{40, 80} {
			got, _, ok := renderMarkdownIncrementalWith(src, width, nil, renderStyledMarkdown)
			if !ok {
				continue // conservative fallback is correct
			}
			normalize := func(s string) string {
				lines := strings.Split(ansi.Strip(s), "\n")
				for i := range lines {
					lines[i] = strings.TrimRight(lines[i], " ")
				}
				return strings.Join(lines, "\n")
			}
			if want := normalize(renderStyledMarkdown(src, width)); normalize(got) != want {
				t.Errorf("case %d width %d: split rendering differs\ngot %q\nwant %q", i, width, normalize(got), want)
			}
		}
	}
}
