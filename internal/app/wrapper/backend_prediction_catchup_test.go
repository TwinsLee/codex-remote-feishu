package wrapper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func catchUpPredictionFixture(t *testing.T, catchUpRate string, configDelay string) (*codexBackendRuntime, chan []byte, predictionEventRecorder) {
	t.Helper()
	runtime := newBackendRuntime(Config{Backend: agentproto.BackendCodex, InstanceID: "instance"}).(*codexBackendRuntime)
	runtime.predictions = newTestPredictionRuntime()
	runtime.predictions.sample = func() float64 { return .5 }
	runtime.predictions.desktopContext = func(context.Context, string) (map[string]any, error) {
		return map[string]any{"locale": "en-US"}, nil
	}
	runtime.predictions.httpClient = &http.Client{Transport: predictionRoundTrip(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.HasSuffix(req.URL.Path, "/predictions/config"):
			body = `{"is_enabled":true,"prompt":"official","prompt_version":"5","prediction_reasoning_effort":"high","live_sample_rate":1,"catch_up_sample_rate":` + catchUpRate + `}`
		case strings.HasSuffix(req.URL.Path, "/statsig/bootstrap"):
			raw, _ := json.Marshal(map[string]string{"statsigPayload": `{"hash_used":"none","user":{"userID":"user","customIDs":{"account_id":"account"}},"dynamic_configs":{"2158536":{"value":{"catch_up_delay_ms":` + configDelay + `}}}}`})
			body = string(raw)
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	t.Cleanup(runtime.CancelPredictions)
	return runtime, make(chan []byte, 16), predictionEventRecorder{make(chan []agentproto.Event, 16)}
}

func catchUpPredictionRequest(id string) agentproto.Command {
	request := predictionRequest()
	request.CommandID = id
	request.Prediction = agentproto.PredictionCommand{GenerationTrigger: agentproto.PredictionTriggerCatchUp}
	return request
}

func catchUpPredictionThread() map[string]any {
	return map[string]any{
		"id": "thread", "status": map[string]any{"type": "idle"}, "source": "appServer",
		"parentThreadId": nil, "attachedToThreadId": nil, "forkedFromId": nil, "ephemeral": false,
		"path": "/isolated/rollout.jsonl", "turns": []any{},
		"cwd": "/isolated", "cliVersion": "0.173.0", "createdAt": 1, "updatedAt": 2,
		"modelProvider": "openai", "preview": "", "projectId": nil, "sessionId": "session",
	}
}

func catchUpPredictionResumed(thread map[string]any) map[string]any {
	return map[string]any{
		"modelProvider": "openai", "model": "supported", "thread": thread, "cwd": "/isolated",
		"approvalPolicy": "never", "approvalsReviewer": "user", "sandbox": map[string]any{"type": "readOnly"},
	}
}

func catchUpPredictionHistory(turns ...map[string]any) map[string]any {
	for _, turn := range turns {
		turn["items"] = []any{}
		turn["itemsView"] = "notLoaded"
	}
	return map[string]any{"data": turns, "nextCursor": "older", "backwardsCursor": nil}
}

func catchUpPredictionResume(t *testing.T, runtime *codexBackendRuntime, frames chan []byte, sender predictionEventRecorder, request agentproto.Command) map[string]any {
	t.Helper()
	if !runtime.HandlePrediction(context.Background(), request, frames, sender) {
		t.Fatal("catch-up request was not intercepted")
	}
	predictionAuthenticate(t, runtime, frames, "user", "account", false)
	resume := predictionFrame(t, frames)
	params, _ := resume["params"].(map[string]any)
	if resume["method"] != "thread/resume" || params["threadId"] != "thread" || params["excludeTurns"] != true {
		t.Fatalf("catch-up must resume without turn bodies, got %#v", resume)
	}
	return resume
}

func catchUpPredictionRead(t *testing.T, runtime *codexBackendRuntime, frames chan []byte, sender predictionEventRecorder, request agentproto.Command) map[string]any {
	t.Helper()
	resume := catchUpPredictionResume(t, runtime, frames, sender, request)
	predictionReply(t, runtime, resume, catchUpPredictionResumed(catchUpPredictionThread()))
	read := predictionFrame(t, frames)
	params, _ := read["params"].(map[string]any)
	if read["method"] != "thread/turns/list" || params["threadId"] != "thread" || params["limit"] != float64(1) ||
		params["sortDirection"] != "desc" || params["itemsView"] != "notLoaded" {
		t.Fatalf("catch-up must read only the latest turn metadata, got %#v", read)
	}
	return read
}

func catchUpPredictionResult(t *testing.T, events predictionEventRecorder, frames <-chan []byte, commandID, source, suggestion string) {
	t.Helper()
	select {
	case frame := <-frames:
		t.Fatalf("unexpected native RPC: %s", frame)
	case batch := <-events.events:
		if len(batch) != 1 || batch[0].Kind != agentproto.EventThreadPredictionResult ||
			batch[0].CommandID != commandID || batch[0].ThreadID != "thread" || batch[0].ErrorMessage != "" ||
			batch[0].Prediction == nil || batch[0].Prediction.SourceTurnID != source || batch[0].Prediction.Suggestion != suggestion {
			t.Fatalf("unexpected catch-up result: %#v", batch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("catch-up result did not arrive")
	}
}

func TestPredictionCatchUpFreezesLatestNativeTurnAndReusesResult(t *testing.T) {
	for _, item := range []struct {
		name, output, suggestion string
	}{
		{name: "suggestion", output: `{"suggestion":"native suggestion"}`, suggestion: "native suggestion"},
		{name: "empty", output: `{"suggestion":null}`},
		{name: "plain", output: " 继续？原因呢？ ", suggestion: "继续？原因呢？"},
		{name: "wrapped", output: "```json\n{\"suggestion\":\"继续\"}\n```", suggestion: "继续"},
	} {
		t.Run(item.name, func(t *testing.T) {
			runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
			history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "interrupted"})
			request := catchUpPredictionRequest("catch-up:first")
			read := catchUpPredictionRead(t, runtime, frames, events, request)
			predictionReply(t, runtime, read, history)
			sample := predictionFrame(t, frames)
			params, _ := sample["params"].(map[string]any)
			metadata, _ := params["responsesapiClientMetadata"].(map[string]any)
			if sample["method"] != "thread/sample" || params["threadId"] != "thread" || params["expectedTurnId"] != "latest" ||
				metadata["prediction_source_turn_id"] != "latest" || metadata["prediction_trigger"] != "catch_up" {
				t.Fatalf("catch-up sampled a different turn or mode: %#v", sample)
			}
			raw, _ := json.Marshal(sample)
			if !runtime.allowPredictionWrite(raw) {
				t.Fatal("catch-up sample failed native write ownership")
			}
			raw, _ = json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": "latest", "text": item.output}})
			observed, err := runtime.ObserveServer(raw)
			if err != nil || !observed.Suppress || len(observed.Events) != 1 || len(observed.OutboundToParent) != 0 {
				t.Fatalf("wrong sample observation: %#v, %v", observed, err)
			}
			events.events <- observed.Events
			catchUpPredictionResult(t, events, frames, request.CommandID, "latest", item.suggestion)

			request.CommandID = "catch-up:cached"
			read = catchUpPredictionRead(t, runtime, frames, events, request)
			predictionReply(t, runtime, read, history)
			catchUpPredictionResult(t, events, frames, request.CommandID, "latest", item.suggestion)
		})
	}
}

func TestPredictionCatchUpZeroRateDoesNotSample(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "0", "0")
	request := catchUpPredictionRequest("catch-up:zero-rate")
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	predictionReply(t, runtime, read, catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"}))
	catchUpPredictionResult(t, events, frames, request.CommandID, "latest", "")
}

func TestPredictionUnknownModeDoesNotPrepare(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	request := predictionRequest()
	request.Prediction.GenerationTrigger = "unexpected"
	runtime.HandlePrediction(context.Background(), request, frames, events)
	catchUpPredictionResult(t, events, frames, request.CommandID, "turn", "")
}

func TestPredictionCatchUpRejectsUnverifiedHistory(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		threadFields map[string]any
		turnFields   map[string]any
		source       string
	}{
		{name: "another thread", threadFields: map[string]any{"id": "another"}},
		{name: "active thread", threadFields: map[string]any{"status": map[string]any{"type": "active"}}},
		{name: "missing runtime status", threadFields: map[string]any{"status": nil}},
		{name: "ephemeral", threadFields: map[string]any{"ephemeral": true}},
		{name: "not persisted", threadFields: map[string]any{"path": nil}},
		{name: "fork", threadFields: map[string]any{"forkedFromId": "root"}},
		{name: "spawned subagent", threadFields: map[string]any{"parentThreadId": "root"}},
		{name: "attached thread", threadFields: map[string]any{"attachedToThreadId": "root"}},
		{name: "direct input unavailable", threadFields: map[string]any{"canAcceptDirectInput": false}},
		{name: "review", threadFields: map[string]any{"source": map[string]any{"subAgent": "review"}}},
		{name: "cron thread", threadFields: map[string]any{"automationKind": "cron"}},
		{name: "heartbeat trigger", turnFields: map[string]any{"turnTrigger": "automation_heartbeat"}},
		{name: "heartbeat trigger prefix", turnFields: map[string]any{"turnTrigger": "automation_heartbeat_job-1"}},
		{name: "cron trigger prefix", threadFields: map[string]any{"threadSource": "automation_cron_job-1"}},
		{name: "latest still running", turnFields: map[string]any{"status": "inProgress"}},
		{name: "latest status unknown", turnFields: map[string]any{"status": "other"}},
		{name: "latest missing id", turnFields: map[string]any{"id": nil}},
		{name: "stale expected source", source: "older"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
			request := catchUpPredictionRequest("catch-up:unverified")
			request.Prediction.SourceTurnID = scenario.source
			if scenario.threadFields != nil {
				resume := catchUpPredictionResume(t, runtime, frames, events, request)
				thread := catchUpPredictionThread()
				for k, v := range scenario.threadFields {
					thread[k] = v
				}
				predictionReply(t, runtime, resume, catchUpPredictionResumed(thread))
				catchUpPredictionResult(t, events, frames, request.CommandID, "", "")
				return
			}
			read := catchUpPredictionRead(t, runtime, frames, events, request)
			latest := map[string]any{"id": "latest", "status": "completed"}
			for k, v := range scenario.turnFields {
				latest[k] = v
			}
			predictionReply(t, runtime, read, catchUpPredictionHistory(latest))
			catchUpPredictionResult(t, events, frames, request.CommandID, "", "")
		})
	}
}

func TestPredictionCatchUpHistoryFailureIsPrivate(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	request := catchUpPredictionRequest("catch-up:read-error")
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	response, _ := json.Marshal(map[string]any{"id": read["id"], "error": map[string]any{"code": -32601, "message": "private history method unavailable"}})
	observed, err := runtime.ObserveServer(response)
	if err != nil || !observed.Suppress || len(observed.Events) != 0 ||
		len(observed.OutboundToParent) != 0 || len(observed.OutboundToChild) != 0 {
		t.Fatalf("history error escaped native isolation: %#v, %v", observed, err)
	}
	catchUpPredictionResult(t, events, frames, request.CommandID, "", "")
}

func TestPredictionCatchUpNeedsExactlyOneLatestHistoryRow(t *testing.T) {
	for _, result := range []any{map[string]any{}, catchUpPredictionHistory(), catchUpPredictionHistory(
		map[string]any{"id": "latest", "status": "completed"}, map[string]any{"id": "older", "status": "completed"},
	)} {
		runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
		request := catchUpPredictionRequest("catch-up:malformed-history")
		read := catchUpPredictionRead(t, runtime, frames, events, request)
		predictionReply(t, runtime, read, result)
		catchUpPredictionResult(t, events, frames, request.CommandID, "", "")
	}
}

func TestPredictionCatchUpCancellationDuringHistoryOrDelay(t *testing.T) {
	for _, phase := range []string{"read", "delay"} {
		t.Run(phase, func(t *testing.T) {
			runtime, frames, events := catchUpPredictionFixture(t, "1", "500")
			request := catchUpPredictionRequest("catch-up:cancel")
			read := catchUpPredictionRead(t, runtime, frames, events, request)
			history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"})
			if phase == "delay" {
				predictionReply(t, runtime, read, history)
				select {
				case frame := <-frames:
					t.Fatalf("sample escaped before official delay: %s", frame)
				case <-time.After(40 * time.Millisecond):
				}
			}
			runtime.HandlePrediction(context.Background(), agentproto.Command{Kind: agentproto.CommandThreadPredictionCancel,
				Prediction: agentproto.PredictionCommand{RequestCommandID: request.CommandID}}, frames, events)
			if phase == "read" {
				predictionReply(t, runtime, read, history)
			}
			select {
			case frame := <-frames:
				t.Fatalf("canceled catch-up sent a later native frame: %s", frame)
			case event := <-events.events:
				t.Fatalf("canceled catch-up sent a later event: %#v", event)
			case <-time.After(520 * time.Millisecond):
			}
		})
	}
}

func TestPredictionCatchUpCacheClearsOnTurnStartOrAccountInvalidation(t *testing.T) {
	for _, invalidation := range []string{
		`{"method":"turn/started","params":{"threadId":"thread","turn":{"id":"new-turn","status":"inProgress","items":[]}}}`,
		`{"method":"account/updated","params":{"authMode":"apiKey"}}`,
	} {
		t.Run(invalidation, func(t *testing.T) {
			runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
			request := catchUpPredictionRequest("catch-up:cache")
			history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"})
			read := catchUpPredictionRead(t, runtime, frames, events, request)
			predictionReply(t, runtime, read, history)
			sample := predictionFrame(t, frames)
			raw, _ := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": "latest", "text": `{"suggestion":null}`}})
			observed, err := runtime.ObserveServer(raw)
			if err != nil || len(observed.Events) != 1 || observed.Events[0].ErrorMessage != "" {
				t.Fatalf("sample did not complete: %#v, %v", observed, err)
			}
			if _, err := runtime.ObserveServer([]byte(invalidation)); err != nil {
				t.Fatal(err)
			}
			request.CommandID = "catch-up:after-invalidation"
			read = catchUpPredictionRead(t, runtime, frames, events, request)
			predictionReply(t, runtime, read, history)
			if next := predictionFrame(t, frames); next["method"] != "thread/sample" {
				t.Fatalf("expected new native sample after invalidation: %#v", next)
			}
		})
	}
}

func TestPredictionCatchUpReusesLiveResultForSameNativeTurn(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	live := predictionRequest()
	live.Prediction.SourceTurnID = "latest"
	runtime.HandlePrediction(context.Background(), live, frames, events)
	predictionAuthenticate(t, runtime, frames, "user", "account", false)
	resume := predictionFrame(t, frames)
	if resume["method"] != "thread/resume" || resume["params"].(map[string]any)["excludeTurns"] != nil {
		t.Fatalf("legacy live preparation changed: %#v", resume)
	}
	predictionReply(t, runtime, resume, map[string]any{"modelProvider": "openai", "model": "supported"})
	sample := predictionFrame(t, frames)
	params, _ := sample["params"].(map[string]any)
	metadata, _ := params["responsesapiClientMetadata"].(map[string]any)
	if sample["method"] != "thread/sample" || metadata["prediction_trigger"] != "live" {
		t.Fatalf("legacy live request changed: %#v", sample)
	}
	raw, _ := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{
		"sourceTurnId": "latest", "text": `{"suggestion":"live candidate"}`,
	}})
	observed, err := runtime.ObserveServer(raw)
	if err != nil || len(observed.Events) != 1 || observed.Events[0].Prediction.Suggestion != "live candidate" {
		t.Fatalf("legacy live result changed: %#v, %v", observed, err)
	}

	request := catchUpPredictionRequest("catch-up:after-live")
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"})
	predictionReply(t, runtime, read, history)
	catchUpPredictionResult(t, events, frames, request.CommandID, "latest", "live candidate")
}

func TestPredictionCatchUpDoesNotSampleAfterNewTurnStartsDuringRead(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	request := catchUpPredictionRequest("catch-up:stale-read")
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	newTurn := []byte(`{"method":"turn/started","params":{"threadId":"thread","turn":{"id":"new-turn","status":"inProgress","items":[]}}}`)
	observed, err := runtime.ObserveServer(newTurn)
	if err != nil || len(observed.Events) != 1 || observed.Events[0].Kind != agentproto.EventTurnStarted {
		t.Fatalf("ordinary new turn was not observed: %#v, %v", observed, err)
	}
	predictionReply(t, runtime, read, catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"}))
	catchUpPredictionResult(t, events, frames, request.CommandID, "", "")
}

func TestPredictionCatchUpCanceledNativeOwnerCannotPopulateCache(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	request := catchUpPredictionRequest("catch-up:cancel-native")
	history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"})
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	predictionReply(t, runtime, read, history)
	sample := predictionFrame(t, frames)
	raw, _ := json.Marshal(sample)
	if sample["method"] != "thread/sample" || !runtime.allowPredictionWrite(raw) {
		t.Fatalf("catch-up did not reach native write: %#v", sample)
	}
	runtime.HandlePrediction(context.Background(), agentproto.Command{Kind: agentproto.CommandThreadPredictionCancel,
		Prediction: agentproto.PredictionCommand{RequestCommandID: request.CommandID}}, frames, events)
	if cancel := predictionFrame(t, frames); cancel["method"] != "thread/sample/cancel" {
		t.Fatalf("native sample did not receive cancellation: %#v", cancel)
	}
	predictionReply(t, runtime, sample, map[string]any{"sourceTurnId": "latest", "text": `{"suggestion":"canceled candidate"}`})

	request.CommandID = "catch-up:fresh-owner"
	read = catchUpPredictionRead(t, runtime, frames, events, request)
	predictionReply(t, runtime, read, history)
	if next := predictionFrame(t, frames); next["method"] != "thread/sample" {
		t.Fatalf("new owner did not get a fresh sample: %#v", next)
	}
	select {
	case event := <-events.events:
		t.Fatalf("canceled request published: %#v", event)
	default:
	}
}

func TestPredictionCatchUpEmptyCacheClearsOnPreferenceInvalidation(t *testing.T) {
	runtime, frames, events := catchUpPredictionFixture(t, "1", "0")
	var disabled atomic.Bool
	runtime.predictions.desktopPreferences = func(context.Context, predictionIdentity) (predictionDesktopPreferences, error) {
		enabled := !disabled.Load()
		return predictionDesktopPreferences{owner: &enabled}, nil
	}
	request := catchUpPredictionRequest("catch-up:cached-empty")
	history := catchUpPredictionHistory(map[string]any{"id": "latest", "status": "completed"})
	read := catchUpPredictionRead(t, runtime, frames, events, request)
	predictionReply(t, runtime, read, history)
	sample := predictionFrame(t, frames)
	raw, _ := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{
		"sourceTurnId": "latest", "text": `{"suggestion":null}`,
	}})
	observed, err := runtime.ObserveServer(raw)
	if err != nil || len(observed.Events) != 1 || observed.Events[0].ErrorMessage != "" {
		t.Fatalf("empty sample did not complete: %#v, %v", observed, err)
	}
	disabled.Store(true)
	select {
	case batch := <-events.events:
		if len(batch) != 1 || batch[0].Kind != agentproto.EventThreadPredictionInvalidated {
			t.Fatalf("empty cache did not observe preference invalidation: %#v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("empty cache stopped watching preferences")
	}
	disabled.Store(false)
	request.CommandID = "catch-up:after-preference-change"
	read = catchUpPredictionRead(t, runtime, frames, events, request)
	predictionReply(t, runtime, read, history)
	if next := predictionFrame(t, frames); next["method"] != "thread/sample" {
		t.Fatalf("old cache survived preference invalidation: %#v", next)
	}
}

func TestPredictionBareNullDoesNotSuppressCatchUp(t *testing.T) {
	r, frames, _ := predictionTimeoutFixture(t)
	sample := predictionTimeoutSample(t, r, frames)
	raw, _ := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": "turn", "text": "null"}})
	observed, err := r.ObserveServer(raw)
	if err != nil || len(observed.Events) != 1 || observed.Events[0].ErrorMessage == "" {
		t.Fatal("bare null must retain its original parse failure")
	}
	r.mu.Lock()
	_, cached := r.predictions.results["thread"]
	r.mu.Unlock()
	if cached {
		t.Fatal("bare null cached as an intentional empty suggestion")
	}
}
