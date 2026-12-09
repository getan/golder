package tui

import (
	"strings"
	"sync"

	"github.com/charmbracelet/glamour"
	gansi "github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/cli/ui"
)

// This file renders assistant turns as Markdown inside the TUI transcript
// (fix #3, mirroring the REPL's ui.RenderMarkdown). The REPL renders once at
// turn-end; the transcript renders incrementally — the still-streaming block
// goes through the same renderer, so styling appears as text arrives and the
// turn-end render is a no-op instead of a flash. Partial Markdown converges as
// more text streams in.
//
// Unlike the REPL's shared renderer (WithWordWrap(0), which relies on the raw
// terminal to soft-wrap), the transcript lives inside a fixed-width viewport
// that does NOT soft-wrap, so we must wrap the Markdown to the content width
// ourselves. Renderers are therefore cached per width and rebuilt when the width
// changes (a resize), which is rare enough that the rebuild cost is negligible.

var (
	mdMu    sync.Mutex
	mdCache = map[int]*glamour.TermRenderer{}
	// mdDark selects the glamour style: a dark palette when true (the default,
	// matching most terminals), a light palette when false. It is set once from
	// the terminal's real background via SetMarkdownDark and never queried at
	// render time — see the comment there.
	mdDark = true
	// mdEpoch counts palette changes. A transcript block caches its rendered
	// Markdown (transcriptBlock.mdOut) keyed by source text, width and this
	// generation: the text and the width can be unchanged while the palette
	// changed under it — exactly what SetMarkdownDark does at startup, when the
	// terminal answers the background-color query — and a stale render would
	// then keep the old colors until that block happened to change again.
	mdEpoch int
)

// markdownEpoch is the current palette generation, for the block-render cache.
func markdownEpoch() int {
	mdMu.Lock()
	defer mdMu.Unlock()
	return mdEpoch
}

// SetMarkdownDark records whether the terminal has a dark background and drops
// the renderer cache so the next render rebuilds with the matching style.
//
// This is the fix for the escape-sequence leak into the input box: glamour's
// WithAutoStyle() detects the palette by issuing its OWN synchronous OSC 11
// background-color query and reading the reply straight from the tty. Under the
// alt-screen, bubbletea already owns the input reader, so that reply
// (\x1b]11;rgb:…\x07) races with — and is swallowed by — bubbletea's parser,
// which then leaks the unparsed tail (e.g. "1;rgb:0000/0000/0000" plus a stray
// SGR mouse report) into the textarea as literal text. We instead let bubbletea
// detect the background the parser-safe way (RequestBackgroundColor →
// BackgroundColorMsg) and feed the result here, then build glamour with a fixed
// WithStandardStyle so it never touches the terminal.
func SetMarkdownDark(dark bool) {
	mdMu.Lock()
	defer mdMu.Unlock()
	if dark == mdDark {
		return
	}
	mdDark = dark
	mdEpoch++
	mdCache = map[int]*glamour.TermRenderer{}
}

// rendererFor returns a glamour renderer that word-wraps to width columns,
// building and caching one per distinct width. A build failure caches nothing
// and returns nil so callers fall back to the raw source. The style is fixed
// (WithStandardStyle) rather than auto-detected, so building a renderer never
// queries the terminal.
func rendererFor(width int) *glamour.TermRenderer {
	mdMu.Lock()
	defer mdMu.Unlock()
	if width < 0 {
		width = 0
	}
	if r, ok := mdCache[width]; ok {
		return r
	}
	wrap := width
	if wrap < 0 {
		wrap = 0
	}
	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(markdownStyle(mdDark)),
		glamour.WithWordWrap(wrap),
	)
	if err != nil {
		return nil
	}
	// Pane/sidebar resizing can visit hundreds of widths in a long session.
	// Only a handful need to stay warm (content width and scrollbar width).
	if len(mdCache) >= 4 {
		clear(mdCache)
	}
	mdCache[width] = r
	return r
}

// markdownStyle returns the base glamour style for the terminal background
// with golder's palette tweaks applied. Three stock choices fight codex
// parity:
//
//   - dark inline code is coral (256-color 203) on a dark chip, so a reply full
//     of `identifiers` — the normal shape of a coding answer — reads as a wall
//     of red. Codex renders inline code as plain cyan, no chip.
//   - link text/labels are bold magenta there; codex uses cyan.
//   - code blocks with no language tag are auto-analysed by chroma, and the
//     guess can mark prose (CJK annotations in a directory listing, say) as
//     Error tokens, which the stock style paints on a red chip (#F05B5B).
//     WithoutCodeBlockErrorChip folds them back into the block's Text style.
//
// Only pointer fields are replaced on a copy of the base config, so the shared
// package-level style is never mutated.
func markdownStyle(dark bool) gansi.StyleConfig {
	cfg := styles.DarkStyleConfig
	codeColor := colorInlineCodeDark
	if !dark {
		cfg = styles.LightStyleConfig
		codeColor = colorInlineCodeLight
	}
	cfg.Code.Color = mdStrPtr(codeColor)
	cfg.Code.BackgroundColor = nil
	cfg.LinkText.Color = mdStrPtr(codeColor)
	cfg.Link.Color = mdStrPtr(codeColor)
	cfg.Image.Color = mdStrPtr(codeColor)
	return ui.WithoutCodeBlockErrorChip(cfg)
}

// mdStrPtr returns a pointer to s for the glamour style fields that use
// optional pointers (the library keeps its own helpers unexported).
func mdStrPtr(s string) *string { return &s }

// renderMarkdown returns src rendered as styled terminal Markdown wrapped to
// width columns. It is gated exactly like the REPL's renderer: when output is
// not an interactive terminal (pipes, tests) the raw source is returned so
// golden tests and machine consumers are unaffected. A nil/broken renderer or a
// render error also returns the raw source, so content is never dropped. The
// trailing newline glamour appends is trimmed so the block joins cleanly with
// its neighbors in the transcript.
func renderMarkdown(src string, width int) string {
	src = clipRenderText(src)
	if !ui.Enabled() {
		return src
	}
	return renderStyledMarkdown(src, width)
}

func renderStyledMarkdown(src string, width int) string {
	if strings.TrimSpace(src) == "" {
		return src
	}
	r := rendererFor(width)
	if r == nil {
		return src
	}
	out, err := r.Render(src)
	if err != nil {
		return src
	}
	// Glamour word-wraps prose to width, but its document margin and
	// non-wrapping elements (code blocks, tables) can still emit lines wider than
	// the content column. The transcript viewport does not clip horizontally, so
	// an over-wide line would spill into (and visually erase) the persistent
	// scrollbar column on its right. Hard-wrap the rendered output — ANSI- and
	// wide-char-aware — so every line fits within width and the scrollbar stays
	// put. Prose already within width is untouched.
	trimmed := strings.Trim(out, "\n")
	if width > 0 {
		trimmed = ansi.Hardwrap(trimmed, width, false)
	}
	// Link against the URLs still intact in src: glamour and Hardwrap may have
	// split one URL across lines, and a fragment alone is a truncated target.
	return linkifyOSC8FromSource(trimmed, src)
}
