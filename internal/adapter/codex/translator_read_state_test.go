package codex

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// B starts before A is delivered. Processing A's ACK and Codex's confirmation
// must not consume B's opportunity, even if a late duplicate of A arrives.
func TestReadSyncOverlappingDeliveries(t *testing.T) {
	tr := NewTranslator("inst")
	observe := func(raw string) Result {
		t.Helper()
		result, err := tr.ObserveServer([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	origin := agentproto.Origin{Surface: "feishu:fixture:user:actor"}
	start := func(turn string) {
		t.Helper()
		_, err := tr.TranslateCommand(agentproto.Command{
			Kind: agentproto.CommandPromptSend, Origin: origin, Target: agentproto.Target{ThreadID: "main"},
			Prompt: agentproto.Prompt{Inputs: []agentproto.Input{{Type: agentproto.InputText, Text: "test"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		observe(fmt.Sprintf(`{"method":"turn/started","params":{"threadId":"main","turn":{"id":%q,"status":"inProgress"}}}`, turn))
	}
	finish := func(turn string) {
		t.Helper()
		observe(fmt.Sprintf(`{"method":"thread/readState/changed","params":{"threadId":"main","readState":{"firstUnread":{"type":"turn","turnId":%q},"revision":"version-%s"}}}`, turn, turn))
		r := observe(fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"main","turn":{"id":%q,"status":"completed"}}}`, turn))
		if len(r.Events) != 1 || !r.Events[0].CanMarkRead {
			t.Fatalf("turn %s lost its own revision", turn)
		}
	}
	ack := func(thread, turn, surface, expected string) {
		t.Helper()
		frames, err := tr.TranslateCommand(agentproto.Command{
			Kind: agentproto.CommandThreadFinalDelivered, Origin: agentproto.Origin{Surface: surface}, Target: agentproto.Target{ThreadID: thread, TurnID: turn},
		})
		if err != nil {
			t.Fatal(err)
		}
		if expected == "" && len(frames) == 0 {
			return
		}
		var req struct {
			Params struct{ ThreadID, ExpectedRevision string }
		}
		if expected == "" || len(frames) != 1 || json.Unmarshal(frames[0], &req) != nil || req.Params.ThreadID != "main" || req.Params.ExpectedRevision != expected {
			t.Fatalf("unexpected read on %s/%s from %s: %q", thread, turn, surface, frames)
		}
	}
	observe(`{"method":"thread/started","params":{"thread":{"id":"main"}}}`)
	start("A")
	finish("A")
	start("B")
	ack("main", "B", origin.Surface, "")
	ack("worker", "A", origin.Surface, "")
	ack("main", "A", "other", "")
	ack("main", "A", origin.Surface, "version-A")
	observe(`{"method":"thread/readState/changed","params":{"threadId":"main","readState":{"firstUnread":null,"revision":"A-read"}}}`)
	finish("B")
	ack("main", "A", origin.Surface, "")
	ack("main", "B", origin.Surface, "version-B")
	ack("main", "B", origin.Surface, "")
}
