package debuglog

import (
	"log"
	"time"
)

// PredictionResult records generation only. The wrapper owns dispatched jobs;
// the orchestrator reports only skips before dispatch. Never pass response
// text, error messages, account data or prompts as an outcome or reason.
func PredictionResult(trigger, thread, turn, command string, started time.Time, outcome, reason string) {
	switch trigger {
	case "":
		trigger = "live"
	case "live", "catch_up":
	default:
		trigger = "unknown"
	}
	var elapsed int64
	if !started.IsZero() {
		elapsed = time.Since(started).Milliseconds()
	}
	if outcome == "" {
		outcome = "unknown"
	}
	log.Printf("prediction result: trigger=%s thread=%s turn=%s command=%s elapsed_ms=%d outcome=%s reason=%s",
		trigger, predictionID(thread), predictionID(turn), predictionID(command), elapsed, outcome, reason)
}

// Keep correlation fields bounded and on one line even for malformed IDs.
func predictionID(id string) string {
	if id == "" || len(id) > 96 {
		return "-"
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == ':') {
			return "-"
		}
	}
	return id
}
