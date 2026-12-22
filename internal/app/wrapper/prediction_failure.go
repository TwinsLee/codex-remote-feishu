package wrapper

import (
	"log"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// A local diagnostic only. Never pass the native frame, the prompt or any of
// this text to the logger, relay events, or the prediction cache.
type predictionFailure struct {
	Time    time.Time `json:"time"`
	Thread  string    `json:"thread"`
	Turn    string    `json:"turn"`
	Command string    `json:"command"`
	Text    string    `json:"text"`
	// Preserve the diagnostic file format. Plain hits now succeed and never reach this file.
	PlainTextHit bool `json:"plain_text_hit"`
}

func newPredictionFailure(event agentproto.Event, text string) *predictionFailure {
	// A stale catch-up returns an empty event. A non-string native field
	// has no model text to retain.
	if text == "" || event.Prediction == nil || event.ErrorMessage == "" {
		return nil
	}
	return &predictionFailure{
		Time: time.Now().UTC(), Thread: event.ThreadID, Turn: event.Prediction.SourceTurnID,
		Command: event.CommandID, Text: text,
	}
}

// Run after releasing the runtime lock. A diagnostic failure must not
// change the result or retry the sample.
func (f *predictionFailure) save(stateDir string) {
	if f == nil || stateDir == "" {
		return
	}
	if err := f.write(stateDir); err != nil {
		log.Print("wrapper: could not save private prediction failure")
	}
}
