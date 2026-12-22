package tui

import (
	"strings"
	"testing"
)

func TestToolCardDefersLargeResultParsingUntilNeeded(t *testing.T) {
	card := &toolCard{name: "bash", state: cardSuccess}
	card.complete(true, strings.Repeat("line of output\n", 5000), nil)
	if card.responseReady || card.response != nil {
		t.Fatal("complete eagerly parsed the response tree")
	}
	_ = card.render(DefaultTheme(), 80)
	if card.responseReady {
		t.Fatal("collapsed rendering parsed the full response tree")
	}
	card.toggleExpanded()
	_ = card.render(DefaultTheme(), 80)
	if !card.responseReady || len(card.response) == 0 {
		t.Fatal("expanded rendering did not parse the response tree")
	}
}

func TestRawPreviewRetainsOnlyVisibleLines(t *testing.T) {
	raw := "first\r\n  second\r\nthird\r\n" + strings.Repeat("hidden\n", 10000) + "\n  \n"
	lines, total := splitRawPreviewLines(raw, 3)
	if len(lines) != 3 || total != 10003 {
		t.Fatalf("preview retained %d lines, total %d; want 3 and 10003", len(lines), total)
	}
	if lines[1].text != "second" || lines[1].depth != 1 {
		t.Fatalf("preview lost indentation or CR normalization: %+v", lines[1])
	}
}

func TestToolCardCollapsedPreviewCapsLongSingleLineRows(t *testing.T) {
	card := &toolCard{name: "bash", state: cardSuccess}
	card.complete(true, strings.Repeat("x", 30000)+"END-MARKER", nil)
	collapsed := stripTCardANSI(card.render(DefaultTheme(), 80))
	if strings.Contains(collapsed, "END-MARKER") {
		t.Fatal("collapsed preview exposed the end of a long single line")
	}
	if lines := strings.Split(collapsed, "\n"); len(lines) != 5 {
		t.Fatalf("collapsed long line = %d rows, want headline + 3 rows + hint: %q", len(lines), collapsed)
	}
	if !strings.Contains(collapsed, "ctrl+t or click to expand") {
		t.Fatalf("collapsed long line is missing the expand hint: %q", collapsed)
	}
}

func TestToolCardRenderCacheIsUsedAndInvalidated(t *testing.T) {
	card := &toolCard{name: "grep", state: cardSuccess}
	card.complete(true, "one\ntwo\nthree", nil)
	first := card.render(DefaultTheme(), 80)
	if !card.cache.valid || card.cache.text != first {
		t.Fatal("render did not populate the per-card cache")
	}
	card.cache.text = "CACHED-SENTINEL"
	if got := card.render(DefaultTheme(), 80); got != "CACHED-SENTINEL" {
		t.Fatalf("unchanged card did not hit cache: %q", got)
	}
	card.toggleExpanded()
	if card.cache.valid {
		t.Fatal("toggleExpanded left a stale cache entry")
	}
}
