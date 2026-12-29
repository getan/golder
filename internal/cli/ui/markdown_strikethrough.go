package ui

import (
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// doubleTildeStrikethrough keeps strikethrough for the explicit `~~text~~`
// form used by Markdown, while leaving single tildes literal. LLMs commonly
// write ranges such as `10~30` and `20~50`; goldmark's stock GFM strikethrough
// parser accepts a single tilde and would pair those into a strikethrough.
type doubleTildeStrikethroughDelimiter struct{}

func (doubleTildeStrikethroughDelimiter) IsDelimiter(b byte) bool {
	return b == '~'
}

func (doubleTildeStrikethroughDelimiter) CanOpenCloser(opener, closer *parser.Delimiter) bool {
	return opener.Char == closer.Char &&
		opener.OriginalLength == 2 &&
		closer.OriginalLength == 2
}

func (doubleTildeStrikethroughDelimiter) OnMatch(int) ast.Node {
	return east.NewStrikethrough()
}

var doubleTildeStrikethroughProcessor = doubleTildeStrikethroughDelimiter{}

type doubleTildeStrikethroughParser struct{}

func (doubleTildeStrikethroughParser) Trigger() []byte {
	return []byte{'~'}
}

func (doubleTildeStrikethroughParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	before := block.PrecendingCharacter()
	line, segment := block.PeekLine()
	node := parser.ScanDelimiter(line, before, 2, doubleTildeStrikethroughProcessor)
	if node == nil || node.OriginalLength != 2 || before == '~' {
		return nil
	}
	node.Segment = segment.WithStop(segment.Start + node.OriginalLength)
	block.Advance(node.OriginalLength)
	pc.PushDelimiter(node)
	return node
}

func (doubleTildeStrikethroughParser) CloseBlock(ast.Node, parser.Context) {}

type doubleTildeStrikethrough struct{}

func (doubleTildeStrikethrough) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(parser.WithInlineParsers(
		util.Prioritized(doubleTildeStrikethroughParser{}, 500),
	))
	m.Renderer().AddOptions(renderer.WithNodeRenderers(
		util.Prioritized(extension.NewStrikethroughHTMLRenderer(), 500),
	))
}
