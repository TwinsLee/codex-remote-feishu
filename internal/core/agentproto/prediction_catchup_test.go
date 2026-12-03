package agentproto

import (
	"encoding/json"
	"testing"
)

func TestPredictionCatchUpCommandPreservesExplicitTrigger(t *testing.T) {
	var command PredictionCommand
	if err := json.Unmarshal([]byte(`{"generationTrigger":"catch_up","instanceId":"instance"}`), &command); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["generationTrigger"] != "catch_up" {
		t.Fatalf("catch_up must survive the wire without becoming live: %s", raw)
	}
}

func TestPredictionCatchUpCapabilityRequiresExplicitDeclaration(t *testing.T) {
	for _, declared := range []bool{false, true} {
		var capabilities Capabilities
		if declared {
			_ = json.Unmarshal([]byte(`{"threadPredictionCatchUp":true}`), &capabilities)
		}
		raw, _ := json.Marshal(EffectiveCapabilitiesForBackend(BackendCodex, capabilities))
		var got map[string]bool
		_ = json.Unmarshal(raw, &got)
		if got["threadPredictionCatchUp"] != declared {
			t.Fatalf("declared=%t capabilities=%s", declared, raw)
		}
	}
}
