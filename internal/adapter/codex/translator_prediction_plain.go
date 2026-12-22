package codex

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kxn/codex-remote-feishu/internal/xutil"
)

// The request already asks for the user's next message. Reject format
// artifacts without guessing the user's language, phrasing or intent.
var predictionNonPlain = regexp.MustCompile(`(?i)^(?:` +
	`(?:null|none|n/a|undefined|true|false|无建议|没有建议|无下一步建议)[.!。！]*$|` +
	`(?:suggestion|下一步建议|下一句建议|建议)\s*[:：=]|` +
	`[-*+•]\s|[0-9]+(?:[.)]\s|、))`)

func plainPredictionSuggestion(text string) string {
	line := xutil.TrimECMAScriptSpace(text)
	if line == "" || len(line) > 200*utf8.UTFMax || utf8.RuneCountInString(line) > 200 {
		return ""
	}
	// Never reinterpret a JSON value, a truncated object or a code block.
	if strings.ContainsAny(line, "{}[]`") || strings.HasPrefix(line, `"`) || json.Valid([]byte(line)) || predictionNonPlain.MatchString(line) {
		return ""
	}
	content := false
	for _, r := range line {
		if r == utf8.RuneError || !unicode.IsGraphic(r) {
			return ""
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSymbol(r) {
			content = true
		}
	}
	if !content {
		return ""
	}
	return line
}
