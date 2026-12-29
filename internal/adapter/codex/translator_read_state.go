package codex

import (
	"encoding/json"
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// The next prompt can start while the previous answer is in flight. Keep
// the completed turn's original revision separate until delivery or a change
// to this thread's read state. Neither slot is persisted or replayed.
type turnReadSync struct {
	active, awaitingDelivery *turnReadCandidate
}

type turnReadCandidate struct {
	thread, turn, surface, revision string
}

func (s *turnReadSync) start(thread, turn string, initiator agentproto.Initiator) {
	if initiator.Kind == agentproto.InitiatorRemoteSurface && thread != "" && turn != "" && initiator.SurfaceSessionID != "" {
		if prev := s.awaitingDelivery; prev != nil && (prev.thread != thread || prev.surface != initiator.SurfaceSessionID) {
			s.awaitingDelivery = nil
		}
		s.active = &turnReadCandidate{thread: thread, turn: turn, surface: initiator.SurfaceSessionID}
		return
	}
	// A local takeover or an unattributed turn on the same thread breaks
	// ownership. Other threads need no special handling for child activity.
	if initiator.Kind == agentproto.InitiatorLocalUI ||
		(s.active != nil && s.active.thread == thread) ||
		(s.awaitingDelivery != nil && s.awaitingDelivery.thread == thread) {
		*s = turnReadSync{}
	}
}

func (s *turnReadSync) observe(message map[string]any) {
	thread := lookupString(message, "params", "threadId")
	state := lookupMap(message, "params", "readState")
	revision := lookupString(state, "revision")
	var turn string
	if lookupString(state, "firstUnread", "type") == "turn" {
		turn = lookupString(state, "firstUnread", "turnId")
	}
	if prev := s.awaitingDelivery; prev != nil && prev.thread == thread && (prev.turn != turn || prev.revision != revision) {
		s.awaitingDelivery = nil
	}
	c := s.active
	if c == nil || c.thread != thread {
		return
	}
	// Before publication we may see the previous turn's read confirmation.
	if c.revision == "" && turn != c.turn {
		return
	}
	// A duplicate is harmless. Never adopt a later revision, even if its
	// firstUnread still points to this turn.
	if turn != c.turn || strings.TrimSpace(revision) == "" || (c.revision != "" && c.revision != revision) {
		s.active = nil
		return
	}
	c.revision = revision
}

func (s *turnReadSync) finish(thread, turn string, initiator agentproto.Initiator, success bool) bool {
	c := s.active
	if c == nil || c.thread != thread || c.turn != turn {
		return false
	}
	s.active = nil
	if !success || c.revision == "" || initiator.Kind != agentproto.InitiatorRemoteSurface || c.surface != initiator.SurfaceSessionID {
		return false
	}
	s.awaitingDelivery = c
	return true
}

func (t *Translator) markDeliveredTurnRead(cmd agentproto.Command) ([][]byte, error) {
	c := t.readSync.awaitingDelivery
	if c == nil || c.thread != cmd.Target.ThreadID || c.turn != cmd.Target.TurnID ||
		c.surface != cmd.Origin.Surface || c.thread != t.currentThreadID {
		return nil, nil
	}
	t.readSync.awaitingDelivery = nil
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
