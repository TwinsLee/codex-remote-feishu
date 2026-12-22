package wrapper

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// Only intercept standard logging in non-parallel tests. The writer is detached
// before inspecting it, so background messages cannot race the assertions.
func capturePredictionLog(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return func() string {
		log.SetOutput(old)
		return buf.String()
	}
}

func checkPredictionLog(t *testing.T, logs, outcome string, fields ...string) {
	t.Helper()
	var entries []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "prediction result:") {
			entries = append(entries, line)
		}
	}
	if len(entries) != 1 {
		t.Fatalf("wanted one prediction result, got %d: %s", len(entries), logs)
	}
	line := entries[0]
	for _, want := range append(fields, "outcome="+outcome+" ", "elapsed_ms=", "thread=thread") {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %q", want, line)
		}
	}
	if strings.Contains(logs, "PRIVATE") || strings.Contains(line, "official prompt") {
		t.Fatalf("unexpected content in prediction log: %q", logs)
	}
}

func TestPredictionLogNativeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		text       any
		outcome    string
		suggestion string
		failed     bool
	}{
		{"null", `{"suggestion":null}`, "suggestion_null", "", false},
		{"bare null", "null", "parse_failed", "", true},
		{"fenced", "```json\n{\"suggestion\":\"PRIVATE\"}\n```", "recovered", "PRIVATE", false},
		{"BOM", "\ufeff" + `{"suggestion":"PRIVATE"}`, "recovered", "PRIVATE", false},
		{"labeled", `建议：{"suggestion":"PRIVATE"}`, "parse_failed", "", true},
		{"blank", `{"suggestion":"  "}`, "suggestion_blank", "", false},
		{"absent", nil, "no_text", "", false},
		{"empty", " ", "no_text", "", false},
		{"malformed text field", 42, "parse_failed", "", false},
		{"plain", " PRIVATE ", "recovered_plain", "PRIVATE", false},
		{"malformed", `{"suggestion":"PRIVATE`, "parse_failed", "", true},
		{"wrong type", `{"suggestion":["PRIVATE"]}`, "parse_failed", "", true},
		{"missing field", `{"PRIVATE":true}`, "parse_failed", "", true},
		{"trailing", `{"suggestion":null} {}`, "parse_failed", "", true},
		{"success", `{"suggestion":" PRIVATE "}`, "generated", "PRIVATE", false},
		{"wrong source", `{"suggestion":"PRIVATE"}`, "source_mismatch", "", true},
		{"native error", nil, "request_failed", "", true},
		{"moderated", `{"suggestion":"PRIVATE"}`, "policy_filtered", "", false},
		{"moderated fence", "```json\n{\"suggestion\":\"PRIVATE\"}\n```", "parse_failed", "", true},
		{"wrong source fence", "```json\n{\"suggestion\":\"PRIVATE\"}\n```", "source_mismatch", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := capturePredictionLog(t)
			r, frames, _ := predictionTimeoutFixture(t)
			sample := predictionTimeoutSample(t, r, frames)
			data := map[string]any{"sourceTurnId": "turn", "text": tc.text}
			reply := map[string]any{"id": sample["id"], "result": data}
			switch tc.name {
			case "wrong source", "wrong source fence":
				data["sourceTurnId"] = "PRIVATE"
			case "native error":
				reply = map[string]any{"id": sample["id"], "error": map[string]any{"code": -32000, "message": "PRIVATE"}}
			case "moderated", "moderated fence":
				r.mu.Lock()
				r.translator.SetPredictionPolicy(json.RawMessage(`{"ubl":["PRIVATE"]}`))
				r.mu.Unlock()
				_, err := r.ObserveServer([]byte(`{"method":"turn/moderationMetadata","params":{"threadId":"thread","turnId":"turn","metadata":{"prompt":{"provider":{"outputs":[{"results":[{"labels":["PRIVATE"]}]}]}}}}}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(reply)
			got, err := r.ObserveServer(raw)
			if err != nil || !got.Suppress || len(got.Events) != 1 {
				t.Fatalf("native result: %v %v", got, err)
			}
			event := got.Events[0]
			if event.Prediction == nil || event.Prediction.Suggestion != tc.suggestion || (event.ErrorMessage != "") != tc.failed {
				t.Fatalf("unexpected relay behavior: %#v", event)
			}
			if duplicate, err := r.ObserveServer(raw); err != nil || len(duplicate.Events) != 0 {
				t.Fatal("late result escaped")
			}
			checkPredictionLog(t, read(), tc.outcome, "command=prediction:test", "turn=turn", "trigger=live")
		})
	}
}

func TestPredictionLogOtherOutcomes(t *testing.T) {
	t.Run("authentication", func(t *testing.T) {
		read := capturePredictionLog(t)
		r, frames, events := predictionTimeoutFixture(t)
		predictionReply(t, r, predictionFrame(t, frames), map[string]any{"authMethod": "apiKey", "authToken": "PRIVATE"})
		catchUpPredictionResult(t, events, frames, "prediction:test", "turn", "")
		checkPredictionLog(t, read(), "request_failed", "reason=auth")
	})
	t.Run("cancel", func(t *testing.T) {
		read := capturePredictionLog(t)
		r, frames, events := predictionTimeoutFixture(t)
		sample := predictionTimeoutSample(t, r, frames)
		cancel := agentproto.Command{Kind: agentproto.CommandThreadPredictionCancel, Prediction: agentproto.PredictionCommand{RequestCommandID: "prediction:test"}}
		r.HandlePrediction(context.Background(), cancel, frames, events)
		r.HandlePrediction(context.Background(), cancel, frames, events)
		predictionReply(t, r, sample, map[string]any{"sourceTurnId": "turn", "text": `{"suggestion":"PRIVATE"}`})
		checkPredictionLog(t, read(), "canceled")
	})
	t.Run("deadline", func(t *testing.T) {
		read := capturePredictionLog(t)
		r, frames, events := predictionTimeoutFixture(t)
		sample := predictionTimeoutSample(t, r, frames)
		r.mu.Lock()
		job := r.predictions.jobs["prediction:test"]
		r.mu.Unlock()
		r.waitPredictionSample(job, time.NewTimer(0), events)
		predictionReply(t, r, sample, map[string]any{"sourceTurnId": "turn", "text": `{"suggestion":"PRIVATE"}`})
		checkPredictionLog(t, read(), "sample_timeout")
	})
	t.Run("catch-up sample rate and cache", func(t *testing.T) {
		r, frames, events := catchUpPredictionFixture(t, "0", "0")
		for _, id := range []string{"first", "cached"} {
			read := capturePredictionLog(t)
			history := catchUpPredictionRead(t, r, frames, events, catchUpPredictionRequest(id))
			predictionReply(t, r, history, catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"}))
			catchUpPredictionResult(t, events, frames, id, "latest", "")
			r.mu.Lock()
			r.mu.Unlock()
			if id == "first" {
				checkPredictionLog(t, read(), "skipped", "reason=sample_rate", "trigger=catch_up", "turn=latest")
			} else {
				checkPredictionLog(t, read(), "cache_hit", "reason=cached_empty", "trigger=catch_up", "turn=latest")
			}
		}
	})
}

func TestPredictionLogHeldResult(t *testing.T) {
	for _, tc := range []struct{ account, outcome string }{{"account", "generated"}, {"changed", "canceled"}} {
		t.Run(tc.outcome, func(t *testing.T) {
			read := capturePredictionLog(t)
			r, _, frames, result := accountPredictionSample(t)
			if _, err := r.ObserveServer([]byte(chatGPTAccountNotice)); err != nil {
				t.Fatal(err)
			}
			probe := predictionFrame(t, frames)
			if got, err := r.ObserveServer(result); err != nil || len(got.Events) != 0 {
				t.Fatal("held response escaped")
			}
			raw, _ := json.Marshal(map[string]any{"id": probe["id"], "result": map[string]any{"authMethod": "chatgpt", "authToken": predictionToken(t, "user", tc.account)}})
			if got, err := r.ObserveServer(raw); err != nil || len(got.Events) != 1 {
				t.Fatal("probe did not settle prediction")
			}
			checkPredictionLog(t, read(), tc.outcome)
		})
	}
}
