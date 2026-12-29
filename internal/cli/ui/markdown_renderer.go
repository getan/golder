package ui

import (
	"bytes"

	gansi "github.com/charmbracelet/glamour/ansi"
	"github.com/muesli/termenv"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"
)

const markdownANSIRendererPriority = 1000

// MarkdownExtensions is the Golder terminal Markdown syntax set: the same GFM
// surface glamour enables (tables, task lists, autolinks) plus definition lists,
// but with strikethrough restricted to explicit double tildes so ranges like
// 10~30 stay literal.
func MarkdownExtensions() []goldmark.Extender {
	return []goldmark.Extender{
		extension.Linkify,
		extension.Table,
		extension.TaskList,
		extension.DefinitionList,
		doubleTildeStrikethrough{},
	}
}

// MarkdownRenderer renders Markdown to ANSI using the same glamour ANSI
// renderer and options golder previously got from glamour.NewTermRenderer,
// with a Golder-controlled goldmark extension set.
type MarkdownRenderer struct {
	md goldmark.Markdown
}

func NewMarkdownRenderer(style gansi.StyleConfig, wordWrap int) *MarkdownRenderer {
	md := goldmark.New(
		goldmark.WithExtensions(MarkdownExtensions()...),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	)
	ar := gansi.NewRenderer(gansi.Options{
		WordWrap:     wordWrap,
		ColorProfile: termenv.TrueColor,
		Styles:       style,
	})
	md.SetRenderer(renderer.NewRenderer(renderer.WithNodeRenderers(
		util.Prioritized(ar, markdownANSIRendererPriority),
	)))
	return &MarkdownRenderer{md: md}
}

func (r *MarkdownRenderer) Render(src string) (string, error) {
	var buf bytes.Buffer
	if err := r.md.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}
