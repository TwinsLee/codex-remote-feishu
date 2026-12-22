package codex

import "testing"

func predictionTextResult(t *testing.T, text string) Result {
	t.Helper()
	tr := NewTranslator("instance-original")
	request := predictionRequest(t, tr, predictionCommand("prediction:test"))
	return predictionResponse(t, tr, request["id"], map[string]any{"sourceTurnId": "source-turn", "text": text}, nil)
}

func TestPredictionUnambiguousFormats(t *testing.T) {
	const object = `{"suggestion":"  继续  "}`
	for _, tc := range []struct{ name, text, want string }{
		{"BOM", "\ufeff" + object, "继续"},
		{"fenced", "```json\n" + object + "\n```", "继续"},
		{"bare fence", "```\n" + object + "\n```", "继续"},
		{"CRLF", " \r\n```JSON\r\n" + object + "\r\n```\r\n", "继续"},
		{"braces and escapes", "\ufeff" + `{"suggestion":"保留 } { 和 \"引号\"\n下一行"}`, "保留 } { 和 \"引号\"\n下一行"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := predictionTextResult(t, tc.text)
			if got.PredictionOutcome != "recovered" || got.PredictionFailedText != "" || len(got.Events) != 1 ||
				got.Events[0].ErrorMessage != "" || got.Events[0].Prediction.Suggestion != tc.want {
				t.Fatalf("unexpected recovery: %+v", got)
			}
		})
	}
}

func TestPredictionAmbiguousFormatsStayRejected(t *testing.T) {
	const object = `{"suggestion":"继续"}`
	const fence = "```json\n" + object + "\n```"
	for _, tc := range []struct{ name, text string }{
		{"bare boolean", "true"},
		{"bare number", "123"},
		{"no suggestion", "NONE"},
		{"lowercase none", " none "},
		{"broken array", "[continue"},
		{"fragment", `"suggestion":"继续"`},
		{"bare key", "suggestion: 继续"},
		{"labeled", "下一步建议：继续"},
		{"fenced text", "```继续```"},
		{"broken quote", `"继续`},
		{"unpaired surrogate", "继续\ufffd"},
		{"hidden control", "继续\u0000检查"},
		{"bidi override", "继续\u202e检查"},
		{"separator", "继续\u2028检查"},
		{"list", "- 继续"},
		{"two candidates", "1. 继续 2. 暂停"},
		{"punctuation", " ... "},
		{"bare null", "null"},
		{"fenced null", "```json\nnull\n```"},
		{"fenced empty result", "```json\n" + `{"suggestion":null}` + "\n```"},
		{"blank", "\ufeff" + `{"suggestion":"  "}`},
		{"label", "建议：" + object},
		{"ending", object + "。"},
		{"trailing explanation", object + "\n以上是建议。"},
		{"extra fields", "\ufeff" + `{"suggestion":"继续","note":"不推荐"}`},
		{"trailing text", fence + " 确认"},
		{"fenced array", "```json\n[" + object + "]\n```"},
		{"string", `"继续"`},
		{"quoted null", `"null"`},
		{"not null", "NULL"},
		{"truncated", "\ufeff" + `{"suggestion":"继续"`},
		{"two objects", object + " " + object},
		{"extra null", object + " null"},
		{"two fenced", fence + "\n" + fence},
		{"wrong language", "```python\n" + object + "\n```"},
		{"no closing fence", "```json\n" + object},
		{"sample", "以下是反例：\n" + object},
		{"qualified", fence + "\n请不要采用这个建议。"},
		{"not an answer", "这是示例，不是建议：" + object},
		{"explanation", "建议：" + object + "\n也可以选择退出。"},
		{"array", "建议：[" + object + "]"},
		{"nested", "建议：{\"value\":" + object + "}"},
		{"truncated outer", "{\"outer\":" + object},
		{"duplicate", "\ufeff" + `{"suggestion":"继续","suggestion":"暂停"}`},
		{"escaped duplicate", "\ufeff" + `{"suggestion":"继续","sugg\u0065stion":null}`},
		{"conflicting casing", "\ufeff" + `{"suggestion":"继续","Suggestion":"暂停"}`},
		{"bad type", "\ufeff" + `{"suggestion":false}`},
		{"broken surrogate", "\ufeff" + `{"suggestion":"\ud800继续"}`},
		{"trailing comma", "\ufeff" + `{"suggestion":"继续",}`},
		{"wrong key", "\ufeff" + `{"Suggestion":"继续"}`},
		{"junk inside fence", "```json\n" + object + " trailing\n```"},
		{"nested label", "建议：建议：" + object},
		{"double colon", "建议：:" + object},
		{"double suffix", object + ".。"},
		{"null and punctuation", "null."},
		{"fenced pair", "```json\n" + object + "\n" + object + "\n```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := predictionTextResult(t, tc.text)
			if got.PredictionOutcome != "parse_failed" || got.PredictionFailedText != tc.text || len(got.Events) != 1 ||
				got.Events[0].ErrorMessage == "" || got.Events[0].Prediction.Suggestion != "" {
				t.Fatalf("ambiguous response changed: %+v", got)
			}
		})
	}
}
