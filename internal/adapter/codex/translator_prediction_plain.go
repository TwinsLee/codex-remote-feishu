package codex

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// These patterns are for local observation only. They must not produce a
// suggestion or change the disposition of a failed sample.
var (
	plainPredictionLine    = regexp.MustCompile(`^[\p{Han}a-zA-Z0-9][\p{Han}a-zA-Z0-9 ，。、？！,.?!]*$`)
	plainPredictionRequest = regexp.MustCompile(`帮我 *[\p{Han}a-zA-Z]|(请你|麻烦你)(先|查|看|检查|分析|解释)|发我看看|给我看看|先[跟和]我讨论|` +
		`^(那|所以)?(为什么|怎么|能不能|能否|有没有|如何|可不可以).+[？?]$`)
	plainPredictionExcluded = regexp.MustCompile(`我会|我来|我可以|我建议|我已经|已完成|已为|帮你|为你|你可以|需要我|希望我|用户希望|用户想|` +
		`例如|比如|示例|反例|候选|无建议|没有建议|或者|[？?].*[？?]|^[0-9一二三]+[.、]`)
)

func plainTextPredictionCandidate(text string) bool {
	if text == "" || len(text) > 200*utf8.UTFMax || utf8.RuneCountInString(text) > 200 {
		return false
	}
	line := strings.Trim(text, " ")
	return plainPredictionLine.MatchString(line) && plainPredictionRequest.MatchString(line) &&
		!plainPredictionExcluded.MatchString(line)
}
