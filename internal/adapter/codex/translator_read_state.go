package codex

import (
	"encoding/json"
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// Codex publishes the unread position before turn/completed. Keep only that
// live revision: a later snapshot can include a newer result at the same position.
type turnReadCandidate struct {
	thread, turn, surface, revision string
	completed                       bool
}

func (t *Translator) observeReadState(message map[string]any) {
	c := t.readCandidate
	if c == nil {
		return
	}
	state := lookupMap(message, "params", "readState")
	revision := lookupString(state, "revision")
	if c.revision != "" || lookupString(message, "params", "threadId") != c.thread ||
		lookupString(state, "firstUnread", "type") != "turn" ||
		lookupString(state, "firstUnread", "turnId") != c.turn || strings.TrimSpace(revision) == "" {
		t.readCandidate = nil
		return
	}
	c.revision = revision
}

func (t *Translator) markDeliveredTurnRead(cmd agentproto.Command) ([][]byte, error) {
	c := t.readCandidate
	if c == nil || !c.completed || c.thread != cmd.Target.ThreadID || c.turn != cmd.Target.TurnID ||
		c.surface != cmd.Origin.Surface || c.thread != t.currentThreadID {
		return nil, nil
	}
	t.readCandidate = nil
	id := t.NextRequest("thread-mark-read")
	const method = "thread/readState/update"
	raw, err := json.Marshal(map[string]any{
		"id": id, "method": method,
		"params": map[string]any{"threadId": c.thread, "expectedRevision": c.revision, "operation": map[string]string{"type": "read"}},
	})
	if err != nil {
		return nil, err
	}
	t.pendingSuppressedResponse[id] = suppressedResponseContext{Action: method, ThreadID: c.thread}
	return [][]byte{append(raw, '\n')}, nil
}
