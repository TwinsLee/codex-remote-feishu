package orchestrator

import (
	"strings"
	"unicode/utf8"
)

// Native async text can repeat just the titles or the complete question list.
// Keep any additional explanation intact; only omit a complete matching copy.
func asyncUserInputContext(context string, questions []asyncUserInputQuestion) string {
	var titles, plain, bulleted []string
	for _, question := range questions {
		titles = append(titles, question.Title)
		plain = append(plain, question.Title)
		bulleted = append(bulleted, question.Title)
		for _, option := range question.Options {
			plain = append(plain, option)
			bulleted = append(bulleted, "- "+option)
		}
	}
	comparable := asyncUserInputComparableText(context)
	for _, lines := range [][]string{titles, plain, bulleted} {
		if comparable == asyncUserInputComparableText(strings.Join(lines, "\n")) {
			return ""
		}
	}
	return context
}

func asyncUserInputComparableText(text string) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// A question message outside the bounded interactive shape uses ordinary text,
// preserving every title and option instead of sending an unusable large card.
func asyncUserInputFitsCard(questions []asyncUserInputQuestion) bool {
	if len(questions) > 16 {
		return false
	}
	textRunes := 0
	for _, question := range questions {
		if len(question.Options) > 16 {
			return false
		}
		textRunes += utf8.RuneCountInString(question.Title)
		for _, option := range question.Options {
			textRunes += utf8.RuneCountInString(option)
		}
	}
	return textRunes <= 1000
}

func asyncUserInputTextFallback(context string, questions []asyncUserInputQuestion) string {
	var text strings.Builder
	text.WriteString(context)
	for _, question := range questions {
		text.WriteString("\n\n问题：")
		text.WriteString(question.Title)
		for _, option := range question.Options {
			text.WriteString("\n- ")
			text.WriteString(option)
		}
	}
	text.WriteString("\n\n问题内容较长，请在当前会话直接回复。")
	return text.String()
}
