package codex

import (
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func TestReconnectProgressPreservesNativeNotificationAndTerminalOutcome(t *testing.T) {
	for _, terminal := range []string{"completed", "interrupted"} {
		t.Run(terminal, func(t *testing.T) {
			tr := NewTranslator("inst-1")
			result, err := tr.ObserveServer([]byte(`{"method":"error","params":{"error":{"message":"Reconnecting... 1/5","additionalDetails":"connection closed","codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":null}}},"willRetry":true,"threadId":"thread-1","turnId":"turn-1"}}`))
			if err != nil || result.Suppress || len(result.Events) != 1 {
				t.Fatalf("expected one progress event and unchanged native stdout: %#v, %v", result, err)
			}
			event := result.Events[0]
			if event.Kind != agentproto.EventProtocolNotice || event.ThreadID != "thread-1" || event.TurnID != "turn-1" || event.ProtocolNotice == nil {
				t.Fatalf("unexpected reconnect event: %#v", event)
			}
			if notice := event.ProtocolNotice; notice.Method != "error" || notice.Kind != "model_reconnect" || notice.Summary != "Reconnecting... 1/5" {
				t.Fatalf("lost original retry progress: %#v", notice)
			}
			if tr.pendingTurnProblems["turn-1"].Message != "connection closed" {
				t.Fatal("progress changed the cached terminal diagnostic")
			}
			completed, err := tr.ObserveServer([]byte(`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","status":"` + terminal + `"}}}`))
			if err != nil || len(completed.Events) != 1 {
				t.Fatalf("unexpected terminal result: %#v, %v", completed, err)
			}
			if got := completed.Events[0]; (got.Problem != nil) != (terminal == "interrupted") || got.Status != terminal {
				t.Fatalf("progress changed the terminal outcome: %#v", got)
			}
		})
	}
}

func TestReconnectProgressDoesNotExposeUnrelatedErrorsOrLoseHelperIdentity(t *testing.T) {
	tr := NewTranslator("inst-1")
	for _, frame := range []string{
		`{"method":"error","params":{"error":{"message":"Reconnecting... 1/5"},"willRetry":false,"threadId":"thread-1","turnId":"turn-1"}}`,
		`{"method":"error","params":{"error":{"message":"tool failed"},"willRetry":true,"threadId":"thread-1","turnId":"turn-1"}}`,
	} {
		result, err := tr.ObserveServer([]byte(frame))
		if err != nil || len(result.Events) != 0 {
			t.Fatalf("unrelated error became reconnect progress: %#v, %v", result, err)
		}
	}
	tr.internalTurnIDs["turn-helper"] = true
	result, err := tr.ObserveServer([]byte(`{"method":"error","params":{"error":{"message":"Reconnecting... waiting for network"},"willRetry":true,"threadId":"thread-1","turnId":"turn-helper"}}`))
	if err != nil || len(result.Events) != 1 || result.Events[0].TrafficClass != agentproto.TrafficClassInternalHelper || result.Events[0].Initiator.Kind != agentproto.InitiatorInternalHelper {
		t.Fatalf("helper retry lost its protocol identity: %#v, %v", result, err)
	}
}
