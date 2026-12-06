package feishu

import (
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Track quote markers using the existing CommonMark parser so literal > lines
// inside code are preserved, including indented code outside lists.
type finalCardBlockquoteParser struct {
	parser.BlockParser
	source  string
	indents map[int]int
}

func (p *finalCardBlockquoteParser) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	_, segment := reader.PeekLine()
	node, state := p.BlockParser.Open(parent, reader, pc)
	if node != nil {
		p.recordIndent(segment.Start)
	}
	return node, state
}

func (p *finalCardBlockquoteParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	_, segment := reader.PeekLine()
	state := p.BlockParser.Continue(node, reader, pc)
	if state&parser.Continue != 0 {
		p.recordIndent(segment.Start)
	}
	return state
}

func (p *finalCardBlockquoteParser) recordIndent(offset int) {
	start := strings.LastIndexByte(p.source[:offset], '\n') + 1
	line := p.source[start:]
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < len(line) && strings.HasPrefix(trimmed, ">") {
		p.indents[start] = len(line) - len(trimmed)
	}
}

func finalCardQuoteIndents(source string) map[int]int {
	if !strings.Contains(source, ">") {
		return nil
	}
	quotes := &finalCardBlockquoteParser{
		BlockParser: parser.NewBlockquoteParser(),
		source:      source,
		indents:     make(map[int]int),
	}
	// Run before the default quote parser (priority 800), retaining its parsing
	// behavior while recording the original source positions.
	md := goldmark.New(goldmark.WithParserOptions(parser.WithBlockParsers(util.Prioritized(quotes, 799))))
	md.Parser().Parse(text.NewReader([]byte(source)))
	return quotes.indents
}

func renderFinalCardBlockquotes(source string, indents map[int]int) string {
	if len(indents) == 0 {
		return source
	}
	var out strings.Builder
	offset := 0
	for _, line := range strings.SplitAfter(source, "\n") {
		out.WriteString(line[indents[offset]:])
		offset += len(line)
	}
	return out.String()
}
