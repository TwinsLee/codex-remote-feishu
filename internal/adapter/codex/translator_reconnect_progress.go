package codex

import (
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func (t *Translator) observeReconnectProgress(message map[string]any, problem agentproto.ErrorInfo) Result {
	summary := strings.TrimSpace(lookupString(message, "params", "error", "message"))
	if !problem.Retryable || problem.ThreadID == "" || !strings.HasPrefix(strings.ToLower(summary), "reconnecting") {
		return Result{}
	}
	return Result{Events: []agentproto.Event{{
		Kind:         agentproto.EventProtocolNotice,
		ThreadID:     problem.ThreadID,
		TurnID:       problem.TurnID,
		TrafficClass: t.trafficClassForTurn(problem.ThreadID, problem.TurnID),
		Initiator:    t.initiatorForTurn(problem.ThreadID, problem.TurnID),
		ProtocolNotice: &agentproto.ProtocolNotice{
			Method:   "error",
			Kind:     "model_reconnect",
			Severity: agentproto.ErrorSeverityWarning,
			ThreadID: problem.ThreadID,
			TurnID:   problem.TurnID,
			Summary:  summary,
		},
	}}}
}
