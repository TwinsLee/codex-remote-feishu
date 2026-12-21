//go:build darwin || linux

package wrapper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func TestPredictionFailureRotationAcrossWriters(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "prediction-failures")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Pre-fill the directory in reverse order. Other files and the newest
	// 1,000 samples must survive independent writers sharing a state directory.
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 999; i >= 0; i-- {
		name := fmt.Sprintf("sample-%s-ABCDEFGHIJKLMNOPQRSTUVWXYZ.json", start.Add(time.Duration(i)*time.Second).Format("20060102T150405.000000000Z"))
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "sample-0000-not-ours.json")
	if err := os.WriteFile(other, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f := predictionFailure{Time: start.Add(time.Hour), Text: fmt.Sprint(i)}
			if err := f.write(state); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1001 {
		t.Fatalf("got %d entries after rotation, want 1,000 samples and one unrelated file: %v", len(files), err)
	}
	if !strings.HasPrefix(files[1].Name(), "sample-20260101T000008.") {
		t.Fatalf("oldest retained sample: %s", files[1].Name())
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "private" {
		t.Fatal("unrelated file changed")
	}
	texts := map[string]bool{}
	for _, entry := range files[len(files)-8:] {
		var f predictionFailure
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil || json.Unmarshal(data, &f) != nil || f.Text == "" || texts[f.Text] {
			t.Fatal("incomplete or duplicate capture")
		}
		texts[f.Text] = true
	}
}

func TestPredictionFailureLocalOnly(t *testing.T) {
	const fenced = "  ```json\n{\"suggestion\":\"PRIVATE 下一句\"}\n```\r\n "
	const malformed = fenced + "请不要采用这个建议。"
	for _, tc := range []struct {
		name string
		text any
		want bool
	}{
		{"multiline", malformed, true},
		{"literal null", "null", true},
		{"recovered", "```json\n{\"suggestion\":\"valid\"}\n```", false},
		{"missing field", `{"PRIVATE":true}`, true},
		{"unrelated field", malformed, true},
		{"non-string", map[string]any{"data": "PRIVATE"}, false},
		{"success", `{"suggestion":"valid"}`, false},
		{"blank", `{"suggestion":"  "}`, false},
		{"intentional silence", `{"suggestion":null}`, false},
		{"no text", nil, false},
		{"canceled", malformed, false},
		{"wrong source", malformed, false},
		{"native error", malformed, false},
		{"disabled", malformed, false},
		{"unsafe permissions", malformed, false},
		{"symlink", malformed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			dir := filepath.Join(state, "prediction-failures")
			switch tc.name {
			case "disabled":
			case "symlink":
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if tc.name == "unsafe permissions" {
					if err := os.Chmod(dir, 0755); err != nil {
						t.Fatal(err)
					}
				}
			}
			cfg := Config{Backend: agentproto.BackendCodex, InstanceID: "instance"}
			cfg.RuntimePaths.StateDir = state
			read := capturePredictionLog(t)
			r, frames, _ := predictionFixtureWithConfig(t, cfg)
			sample := predictionTimeoutSample(t, r, frames)
			data := map[string]any{"sourceTurnId": "turn", "text": tc.text, "other": "EXCLUDED"}
			reply := map[string]any{"id": sample["id"], "result": data}
			switch tc.name {
			case "wrong source":
				data["sourceTurnId"] = "wrong"
			case "native error":
				reply["error"] = map[string]any{"code": -32000, "message": "unavailable"}
			case "canceled":
				r.HandlePrediction(context.Background(), agentproto.Command{Kind: agentproto.CommandThreadPredictionCancel, Prediction: agentproto.PredictionCommand{RequestCommandID: "prediction:test"}}, frames, nil)
			}
			raw, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "unrelated field" {
				// A second, differently cased key must not overwrite the actual
				// text that the translator parsed.
				raw = append(raw[:len(raw)-2], []byte(`,"texT":"EXCLUDED"}}`)...)
			}
			got, err := r.ObserveServer(raw)
			if err != nil || !got.Suppress {
				t.Fatalf("sample: %v %v", got, err)
			}
			if dup, err := r.ObserveServer(raw); err != nil || len(dup.Events) != 0 {
				t.Fatal("duplicate escaped")
			}
			logs := read()
			relay, err := json.Marshal(got)
			if err != nil || bytes.Contains(relay, []byte("PRIVATE")) || strings.Contains(logs, "PRIVATE") {
				t.Fatal("failed sample leaked to relay or normal log")
			}
			if tc.want || tc.name == "disabled" || tc.name == "unsafe permissions" || tc.name == "symlink" {
				checkPredictionLog(t, logs, "parse_failed")
				if len(got.Events) != 1 || got.Events[0].ErrorMessage == "" || got.Events[0].Prediction.Suggestion != "" {
					t.Fatal("diagnostics changed the failure event")
				}
			}
			files, err := os.ReadDir(dir)
			if tc.name == "disabled" {
				if !os.IsNotExist(err) {
					t.Fatal("enabled without user opting in")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if len(files) != 0 {
					t.Fatalf("unexpected capture: %v", files)
				}
				return
			}
			if len(files) != 1 {
				t.Fatalf("want exactly one private failure record, got %d", len(files))
			}
			info, err := files[0].Info()
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
				t.Fatal("not a private file")
			}
			body, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
			if err != nil || bytes.Contains(body, []byte("EXCLUDED")) || bytes.Contains(body, []byte("official prompt")) {
				t.Fatal("stored data outside result.text")
			}
			var record struct {
				Time                        time.Time
				Thread, Turn, Command, Text string
			}
			if err := json.Unmarshal(body, &record); err != nil || record.Time.IsZero() || record.Thread != "thread" || record.Turn != "turn" || record.Command != "prediction:test" || record.Text != tc.text {
				t.Fatalf("did not preserve text and source: %+v err=%v", record, err)
			}
		})
	}
}

func TestPredictionPlainTextObservation(t *testing.T) {
	const request = "帮我看看 PRIVATE 的问题，先跟我讨论，别动手。"
	for _, tc := range []struct {
		name string
		text string
		hit  bool
	}{
		{"request", request, true},
		{"direct question", "为什么这次只显示了两条？", true},
		{"request in context", "这份草稿发我看看，里面的标题是不是重复了？", true},
		{"constraint", "好，换个角度分析。先跟我讨论，别动手。", true},
		{"200 runes", "帮我" + strings.Repeat("查", 198), true},
		{"201 runes", "帮我" + strings.Repeat("查", 199), false},
		{"moderated", request, false},
		{"no request", "继续", false},
		{"no suggestion", "NONE", false},
		{"bare null", "null", false},
		{"assistant", "你把原文发我看看，我来帮你判断。", false},
		{"assistant question", "需要我帮你继续检查吗？", false},
		{"request for input", "请你提供完整信息，方便进一步排查。", false},
		{"incomplete request", "帮我", false},
		{"explanation", "用户希望我回答为什么没有显示？", false},
		{"example", "例如，帮我看看这份草稿。", false},
		{"two candidates", "帮我看一下？或者你先改一下？", false},
		{"label", "下一步建议：帮我看看。", false},
		{"markup", "- 帮我看看。", false},
		{"code", "帮我看看 `foo()` 的结果。", false},
		{"partial JSON", `{"suggestion":"帮我看看`, false},
		{"quoted", `"帮我看看"`, false},
		{"two lines", "帮我看看。\n先跟我讨论。", false},
		{"invisible line break", "帮我看看。\u2028先跟我讨论。", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			dir := filepath.Join(state, "prediction-failures")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			cfg := Config{Backend: agentproto.BackendCodex, InstanceID: "instance"}
			cfg.RuntimePaths.StateDir = state
			read := capturePredictionLog(t)
			r, frames, _ := predictionFixtureWithConfig(t, cfg)
			sample := predictionTimeoutSample(t, r, frames)
			if tc.name == "moderated" {
				r.mu.Lock()
				r.translator.SetPredictionPolicy(json.RawMessage(`{"ubl":["PRIVATE"]}`))
				r.mu.Unlock()
				if _, err := r.ObserveServer([]byte(`{"method":"turn/moderationMetadata","params":{"threadId":"thread","turnId":"turn","metadata":{"prompt":{"provider":{"outputs":[{"results":[{"labels":["PRIVATE"]}]}]}}}}}`)); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": "turn", "text": tc.text}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.ObserveServer(raw)
			if err != nil || !got.Suppress || len(got.Events) != 1 || got.Events[0].ErrorMessage == "" || got.Events[0].Prediction.Suggestion != "" || len(got.OutboundToChild)+len(got.OutboundToParent) != 0 {
				t.Fatal("observation changed the failure event")
			}
			r.mu.Lock()
			_, cached := r.predictions.results["thread"]
			r.mu.Unlock()
			logs := read()
			checkPredictionLog(t, logs, "parse_failed", "reason=native")
			relay, err := json.Marshal(got)
			if err != nil || cached || bytes.Contains(relay, []byte("PRIVATE")) || strings.Contains(logs+string(relay), "plain_text_hit") {
				t.Fatal("local observation escaped")
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatal("expected a single private failure record")
			}
			body, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
			var record struct {
				Text string `json:"text"`
				Hit  *bool  `json:"plain_text_hit"`
			}
			if err != nil || json.Unmarshal(body, &record) != nil || record.Text != tc.text || record.Hit == nil || *record.Hit != tc.hit {
				t.Fatalf("expected private plain_text_hit=%t and unchanged text", tc.hit)
			}
		})
	}
}
