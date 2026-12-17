package feishu

import (
	"regexp"
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/markdown"
)

const finalCardMarkdownTableLimit = 5

func finalReplyCardDocument(title, subtitle, body, themeKey string, extraElements []map[string]any) *cardDocument {
	components := make([]cardComponent, 0, len(extraElements)+1)
	if strings.TrimSpace(body) != "" {
		components = append(components, cardMarkdownComponent{Content: body})
	}
	for _, element := range extraElements {
		components = append(components, newRawCardComponent(element))
	}
	return newCardDocumentWithHeader(title, cardTextTagPlainText, subtitle, cardTextTagLarkMarkdown, themeKey, components...)
}

func renderFinalCardMarkdown(text string) string {
	return renderFinalCardMarkdownUnit(parseFinalReplyUnit(text))
}

func renderFinalCardMarkdownUnit(unit finalReplyUnit) string {
	var out strings.Builder
	tableCount := 0
	segments := unit.segments()
	for i, segment := range segments {
		text := renderFinalCardSourcePrefixes(segment.source, segment.prefixes)
		if segment.fenced {
			rendered := renderFinalCardFence(text)
			if i+1 < len(segments) {
				// A container can end an unclosed source fence. Flattening the
				// container must not swallow the following prose into code.
				rendered = closeFinalCardDisplayFence(rendered)
			}
			out.WriteString(rendered)
			continue
		}
		out.WriteString(renderFinalCardMarkdownInline(normalizeFinalCardMarkdownTables(text, &tableCount)))
	}
	return out.String()
}

func closeFinalCardDisplayFence(text string) string {
	openingEnd := strings.IndexByte(text, '\n')
	if openingEnd < 0 {
		openingEnd = len(text)
	}
	char, count, ok := markdown.FenceMarker(text[:openingEnd])
	if !ok {
		return text
	}
	body := strings.TrimRight(text, "\r\n")
	lastStart := strings.LastIndexByte(body, '\n') + 1
	if lastStart > 0 && markdown.IsClosingFence(body[lastStart:], char, count) {
		return text
	}
	newline := "\n"
	if strings.HasSuffix(text[:openingEnd], "\r") {
		newline = "\r\n"
	}
	if !strings.HasSuffix(text, "\n") {
		text += newline
	}
	return text + strings.Repeat(string(char), count) + newline
}

func renderFinalCardFence(text string) string {
	lines := strings.SplitAfter(text, "\n")
	opening := strings.TrimLeft(lines[0], " \t")
	indent := 0
	for _, char := range lines[0][:len(lines[0])-len(opening)] {
		if char == '\t' {
			indent += 4 - indent%4
		} else {
			indent++
		}
	}
	fenceChar, fenceCount, ok := markdown.FenceMarker(opening)
	if !ok {
		// Container prefixes are part of quoted code, whose outer quote
		// indentation was already normalized before fence segmentation.
		return text
	}
	for i, line := range lines {
		if i == 0 || markdown.IsClosingFence(line, fenceChar, fenceCount) {
			lines[i] = strings.TrimLeft(line, " \t")
			continue
		}
		// Remove only the outer indent; a tab can leave relative indentation.
		offset, columns := 0, 0
		for offset < len(line) && columns < indent && (line[offset] == ' ' || line[offset] == '\t') {
			if line[offset] == '\t' {
				columns += 4 - columns%4
			} else {
				columns++
			}
			offset++
		}
		lines[i] = line[offset:]
		if columns > indent {
			lines[i] = strings.Repeat(" ", columns-indent) + lines[i]
		}
	}
	return strings.Join(lines, "")
}

func normalizeFinalCardSource(text string) string {
	segments := markdown.SplitFenceSegments(text)
	if len(segments) == 0 {
		return ""
	}
	var out strings.Builder
	tableCount := 0
	for _, segment := range segments {
		if segment.Fenced {
			out.WriteString(segment.Text)
			continue
		}
		out.WriteString(normalizeFinalCardMarkdownTables(segment.Text, &tableCount))
	}
	return out.String()
}

func normalizeFinalCardMarkdownTables(text string, tableCount *int) string {
	if text == "" {
		return ""
	}
	lines := strings.SplitAfter(text, "\n")
	if len(lines) == 0 {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(lines); {
		if !startsFinalCardMarkdownTable(lines, i) {
			out.WriteString(lines[i])
			i++
			continue
		}
		end := endFinalCardMarkdownTable(lines, i)
		block := strings.Join(lines[i:end], "")
		*tableCount = *tableCount + 1
		if *tableCount <= finalCardMarkdownTableLimit {
			out.WriteString(block)
		} else {
			out.WriteString(renderOverflowFinalCardTable(block))
		}
		i = end
	}
	return out.String()
}

func startsFinalCardMarkdownTable(lines []string, index int) bool {
	if index < 0 || index+1 >= len(lines) {
		return false
	}
	return isFinalCardMarkdownTableHeaderLine(lines[index]) && isFinalCardMarkdownTableSeparatorLine(lines[index+1])
}

func endFinalCardMarkdownTable(lines []string, start int) int {
	end := start + 2
	for end < len(lines) && isFinalCardMarkdownTableRowLine(lines[end]) {
		end++
	}
	return end
}

func isFinalCardMarkdownTableHeaderLine(line string) bool {
	line = strings.TrimSpace(strings.TrimRight(line, "\n"))
	if line == "" || strings.Contains(line, "```") || strings.Contains(line, "~~~") {
		return false
	}
	return strings.Count(line, "|") >= 1
}

func isFinalCardMarkdownTableSeparatorLine(line string) bool {
	line = strings.TrimSpace(strings.TrimRight(line, "\n"))
	if line == "" || !strings.Contains(line, "|") || !strings.Contains(line, "-") {
		return false
	}
	if strings.HasPrefix(line, "|") {
		line = strings.TrimPrefix(line, "|")
	}
	if strings.HasSuffix(line, "|") {
		line = strings.TrimSuffix(line, "|")
	}
	parts := strings.Split(line, "|")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return false
		}
		part = strings.Trim(part, ":")
		if len(part) < 3 {
			return false
		}
		for _, ch := range part {
			if ch != '-' {
				return false
			}
		}
	}
	return true
}

func isFinalCardMarkdownTableRowLine(line string) bool {
	line = strings.TrimSpace(strings.TrimRight(line, "\n"))
	return line != "" && strings.Contains(line, "|")
}

func renderOverflowFinalCardTable(block string) string {
	hasTrailingNewline := strings.HasSuffix(block, "\n")
	block = strings.TrimRight(block, "\n")
	if block == "" {
		return ""
	}
	rendered := markdownFencedCodeBlock("text", block)
	if hasTrailingNewline {
		return rendered + "\n"
	}
	return rendered
}

func renderFinalCardMarkdownInline(text string) string {
	if text == "" {
		return ""
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '`' {
			run := markdown.ConsecutiveByteRun(text, i, '`')
			close := markdown.ClosingBacktickRun(text, i+run, run)
			if close < 0 {
				out.WriteString(text[i:])
				break
			}
			out.WriteString(text[i : close+run])
			i = close + run
			continue
		}
		if strings.HasPrefix(text[i:], "![") && !escapedImageMarker(text, i) {
			if end, label, target, ok := markdown.ParseMarkdownLinkAt(text, i+1); ok {
				rendered := renderFinalCardImage(label, target)
				// A preceding exclamation mark must not turn the link back into an image.
				if strings.HasSuffix(out.String(), "!") && strings.HasPrefix(rendered, "[") {
					out.WriteByte(' ')
				}
				out.WriteString(rendered)
				i = end
				continue
			}
		}
		if text[i] == '[' {
			end, label, target, ok := markdown.ParseMarkdownLinkAt(text, i)
			// A linked image is one clickable label, not two nested links.
			if ok && strings.HasPrefix(label, "![") && end < len(text) && text[end] == ']' {
				if outerEnd, outerTarget, linked := markdown.ParseLinkDestinationAt(text, end+1); linked {
					out.WriteString(renderFinalCardImageLink(label[2:], outerTarget))
					i = outerEnd
					continue
				}
			}
			if ok && shouldNeutralizeFinalMarkdownTarget(target) {
				out.WriteString(renderNeutralizedLocalMarkdownLink(label, target))
				i = end
				continue
			}
			if ok {
				out.WriteString(text[i:end])
				i = end
				continue
			}
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String()
}

func escapedImageMarker(text string, pos int) bool {
	start := pos
	for start > 0 && text[start-1] == '\\' {
		start--
	}
	return (pos-start)%2 != 0
}

var (
	feishuImageKey = regexp.MustCompile(`^img_[a-zA-Z0-9_-]+$`)
	imageLinkTitle = regexp.MustCompile(`\s+(?:"[^"]*"|'[^']*'|\([^()]*\))$`)
)

func renderFinalCardImage(label, target string) string {
	// Feishu Markdown takes an uploaded image key here. A preview URL in
	// this position can cause the platform to reject the entire card.
	if feishuImageKey.MatchString(target) {
		return "![" + label + "](" + target + ")"
	}
	return renderFinalCardImageLink(label, target)
}

func renderFinalCardImageLink(label, target string) string {
	target = imageLinkTitle.ReplaceAllString(strings.TrimSpace(target), "")
	if strings.HasPrefix(target, "<") && strings.HasSuffix(target, ">") {
		target = strings.TrimSpace(target[1 : len(target)-1])
	}
	if strings.TrimSpace(label) == "" {
		label = "查看图片"
	}
	if target == "" {
		return label
	}
	scheme, _, ok := strings.Cut(target, "://")
	if ok && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) {
		return "[" + label + "](" + target + ")"
	}
	return renderNeutralizedLocalMarkdownLink(label, target)
}

func shouldNeutralizeFinalMarkdownTarget(target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	if strings.HasPrefix(target, "<") && strings.HasSuffix(target, ">") {
		target = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">"))
	}
	if target == "" || strings.HasPrefix(target, "#") {
		return false
	}
	if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
		return false
	}
	return true
}

func renderNeutralizedLocalMarkdownLink(label, target string) string {
	label = strings.TrimSpace(label)
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "<") && strings.HasSuffix(target, ">") {
		target = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">"))
	}
	targetLiteral := markdownCodeSpan(target)
	switch {
	case label == "":
		return targetLiteral
	case label == target:
		return label
	default:
		return label + " (" + targetLiteral + ")"
	}
}

func markdownCodeSpan(text string) string {
	run := maxBacktickRun(text) + 1
	fence := strings.Repeat("`", run)
	return fence + text + fence
}

func maxBacktickRun(text string) int {
	maxRun := 0
	current := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '`' {
			current++
			if current > maxRun {
				maxRun = current
			}
			continue
		}
		current = 0
	}
	return maxRun
}
