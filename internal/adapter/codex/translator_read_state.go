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
	// Only correlation IDs for this turn. Children never get read candidates.
	subagents map[string]string // announced thread -> observed child turn
}

func (c *turnReadCandidate) observeSubagent(thread, turn string, item map[string]any) {
	if c == nil || c.completed || item["type"] != "subAgentActivity" ||
		(item["kind"] != "started" && item["kind"] != "interacted") {
		return
	}
	if thread != c.thread || turn != c.turn {
		return
	}
	child, _ := item["agentThreadId"].(string)
	if strings.TrimSpace(child) == "" || child == thread {
		return
	}
	if c.subagents == nil {
		c.subagents = make(map[string]string)
	}
	if _, known := c.subagents[child]; !known {
		c.subagents[child] = ""
	}
}

// A shared root alone can also mean delegated work in another user thread.
// Require the parent's announcement AND a matching root. Never mask new
// local/remote input, or a completion for a different turn.
func (c *turnReadCandidate) subagentTurn(thread, turn string, initiator agentproto.Initiator, message map[string]any) bool {
	if c == nil || initiator.Kind != agentproto.InitiatorUnknown || turn == "" || turn == c.turn {
		return false
	}
	observed, announced := c.subagents[thread]
	if !announced || lookupString(message, "params", "turn", "rootTurnId") != c.turn {
		return false
	}
	if message["method"] == "turn/started" {
		c.subagents[thread] = turn
		return true
	}
	return observed == turn
}

func (t *Translator) observeReadState(message map[string]any) {
	c := t.readCandidate
	if c == nil {
		return
	}
	thread := lookupString(message, "params", "threadId")
	if c.subagents[thread] != "" {
		return
	}
	state := lookupMap(message, "params", "readState")
	revision := lookupString(state, "revision")
	if c.revision != "" || thread != c.thread ||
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
