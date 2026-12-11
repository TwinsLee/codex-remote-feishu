package codex

import (
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func (t *Translator) observeReconnectProgress(message map[string]any, problem agentproto.ErrorInfo) Result {
	summary := strings.TrimSpace(lookupString(message, "params", "error", "message"))
	if !problem.Retryable || problem.ThreadID == "" {
		return Result{}
	}
	kind := "model_reconnect"
	var retryAtUnixMs int64
	if capacity := lookupMap(message, "params", "modelCapacityRetry"); capacity != nil && problem.TurnID != "" {
		kind = "model_capacity_retry"
		summary = "Model is at capacity"
		// Native JSON numbers are decoded as float64. Accept exact, positive milliseconds.
		if millis, ok := capacity["retryAtUnixMs"].(float64); ok && millis > 0 && millis < 1<<53 && millis == float64(int64(millis)) {
			retryAtUnixMs = int64(millis)
		}
	} else if !strings.HasPrefix(strings.ToLower(summary), "reconnecting") {
		return Result{}
	}
	return Result{Events: []agentproto.Event{{
		Kind:         agentproto.EventProtocolNotice,
		ThreadID:     problem.ThreadID,
		TurnID:       problem.TurnID,
		TrafficClass: t.trafficClassForTurn(problem.ThreadID, problem.TurnID),
		Initiator:    t.initiatorForTurn(problem.ThreadID, problem.TurnID),
		ProtocolNotice: &agentproto.ProtocolNotice{
			Method:        "error",
			Kind:          kind,
			Severity:      agentproto.ErrorSeverityWarning,
			ThreadID:      problem.ThreadID,
			TurnID:        problem.TurnID,
			Summary:       summary,
			RetryAtUnixMs: retryAtUnixMs,
		},
	}}}
}
