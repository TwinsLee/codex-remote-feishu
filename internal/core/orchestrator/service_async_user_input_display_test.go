package orchestrator

import (
	"strings"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func TestAsyncUserInputOmitsOnlyFullyRepeatedContext(t *testing.T) {
	single := []asyncUserInputQuestion{{Title: "允许切换吗？", Options: []string{"允许全部空闲后切换", "先保留候选"}}}
	multiple := []asyncUserInputQuestion{
		single[0],
		{Title: "补充要求", Options: []string{"只保留缓存", "全部保留"}},
	}
	for _, test := range []struct {
		name        string
		text        string
		questions   []asyncUserInputQuestion
		wantContext bool
	}{
		{name: "title only", text: "允许切换吗？", questions: single},
		{name: "plain options", text: "允许切换吗？\n允许全部空闲后切换\n先保留候选", questions: single},
		{name: "bulleted options", text: "允许切换吗？\n- 允许全部空闲后切换\n- 先保留候选", questions: single},
		{name: "surrounding whitespace and blank lines", text: " \n允许切换吗？ \n\n\t- 允许全部空闲后切换 \n- 先保留候选\t\n ", questions: single},
		{name: "multiple titles", text: "允许切换吗？\n\n补充要求", questions: multiple},
		{name: "multiple plain options", text: "允许切换吗？\n允许全部空闲后切换\n先保留候选\n\n补充要求\n只保留缓存\n全部保留", questions: multiple},
		{name: "multiple bulleted options", text: "允许切换吗？\n- 允许全部空闲后切换\n- 先保留候选\n\n补充要求\n- 只保留缓存\n- 全部保留", questions: multiple},
		{name: "separate explanation", text: "只在所有实例空闲后操作。", questions: single, wantContext: true},
		{name: "explanation before questions", text: "请先保存工作。\n允许切换吗？\n- 允许全部空闲后切换\n- 先保留候选", questions: single, wantContext: true},
		{name: "explanation after questions", text: "允许切换吗？\n- 允许全部空闲后切换\n- 先保留候选\n请先保存工作。", questions: single, wantContext: true},
		{name: "only one of multiple questions", text: "允许切换吗？\n- 允许全部空闲后切换\n- 先保留候选", questions: multiple, wantContext: true},
		{name: "missing option", text: "允许切换吗？\n- 允许全部空闲后切换", questions: single, wantContext: true},
		{name: "different content layout", text: "允许切换吗？ 允许全部空闲后切换 先保留候选", questions: single, wantContext: true},
		{name: "different list marker", text: "允许切换吗？\n* 允许全部空闲后切换\n* 先保留候选", questions: single, wantContext: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, _ := asyncQuestionService(t)
			event := asyncQuestionEvent("context-dedup")
			event.Metadata["text"] = test.text
			event.Metadata["questions"] = test.questions
			events := svc.ApplyAgentEvent("inst-1", event)
			page := asyncPage(t, events)
			foundContext := false
			for _, section := range page.BodySections {
				if section.Label == "说明" {
					foundContext = true
					if test.wantContext && (len(section.Lines) != 1 || section.Lines[0] != test.text) {
						t.Fatalf("additional explanation must remain unchanged: %#v", section)
					}
				}
			}
			if foundContext != test.wantContext {
				t.Fatalf("explanation shown=%v, want %v; sections=%#v", foundContext, test.wantContext, page.BodySections)
			}
			if !containsSectionLine(page, "允许切换吗？") || !containsSectionLine(page, "允许全部空闲后切换") || !containsSectionLine(page, "先保留候选") {
				t.Fatal("deduplication must retain the question and every option")
			}
			if len(page.Sections[0].Entries[0].Buttons) != 2 || page.Sections[0].Entries[0].Form == nil {
				t.Fatal("deduplication must retain answer controls")
			}
		})
	}
}

func TestAsyncUserInputOversizedQuestionsUseCompleteTextFallback(t *testing.T) {
	for _, kind := range []string{"title", "option", "questions", "options"} {
		t.Run(kind, func(t *testing.T) {
			svc, _ := asyncQuestionService(t)
			event := asyncQuestionEvent("oversized-" + kind)
			event.Metadata["text"] = "请先保存文件。"
			questions := []asyncUserInputQuestion{{Title: "如何处理？", Options: []string{"保留", "删除"}}}
			switch kind {
			case "title":
				questions[0].Title = strings.Repeat("长题目", 5000) + "题目结尾"
			case "option":
				questions[0].Options[0] = strings.Repeat("长选项", 5000) + "选项结尾"
			case "questions":
				for len(questions) < 17 {
					questions = append(questions, questions[0])
				}
			case "options":
				for len(questions[0].Options) < 17 {
					questions[0].Options = append(questions[0].Options, "其他选项")
				}
			}
			event.Metadata["questions"] = questions
			events := svc.ApplyAgentEvent("inst-1", event)
			var text strings.Builder
			for _, output := range events {
				if output.PageView != nil {
					t.Fatal("oversized questions must not create an unsendable card")
				}
				if output.Block != nil {
					text.WriteString(output.Block.Text)
				}
			}
			if !strings.Contains(text.String(), "请先保存文件") || !strings.Contains(text.String(), "直接回复") {
				t.Fatal("fallback dropped context or the next action")
			}
			if kind == "title" && !strings.Contains(text.String(), "题目结尾") || kind == "option" && !strings.Contains(text.String(), "选项结尾") {
				t.Fatal("fallback truncated the original question or option")
			}
			if again := svc.ApplyAgentEvent("inst-1", event); len(again) != 0 {
				t.Fatal("fallback replay duplicated the question")
			}
		})
	}
}

func TestAsyncUserInputMaximumInteractiveShapeFitsTransport(t *testing.T) {
	for _, char := range []string{"问", "<", "😀"} {
		t.Run(char, func(t *testing.T) {
			questions := make([]asyncUserInputQuestion, 16)
			for i := range questions {
				questions[i].Title = strings.Repeat(char, 28)
				questions[i].Options = make([]string, 16)
				for j := range questions[i].Options {
					questions[i].Options[j] = strings.Repeat(char, 2)
				}
			}
			if !asyncUserInputFitsCard(questions) {
				t.Fatal("fixture should fit supported interactive shape")
			}
			record := &asyncUserInputRecord{ID: strings.Repeat("id", 100), ThreadID: "thread-1", Questions: questions, Context: strings.Repeat(char, 1000), Revision: 1}
			for i := 0; i <= len(questions); i++ {
				record.Submitted = i == len(questions)
				page := asyncUserInputPageEvent(&state.SurfaceConsoleRecord{SurfaceSessionID: "surface-1"}, record, "", "").PageView
				assertAsyncContextCardBudget(t, page)
				record.Answers = append(record.Answers, strings.Repeat(char, 5000))
			}
		})
	}
}
