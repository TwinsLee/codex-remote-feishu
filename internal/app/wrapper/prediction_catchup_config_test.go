package wrapper

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func TestPredictionCatchUpUsesSeparateOfficialSampleRate(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		want        float64
	}{
		{"default", "", 1},
		{"disabled", `,"catch_up_sample_rate":0`, 0},
		{"fraction", `,"catch_up_sample_rate":0.25`, .25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := parsePredictionConfig([]byte(`{"is_enabled":true,"prompt":"official","prompt_version":"v1","prediction_reasoning_effort":"","live_sample_rate":0.75` + tc.extra + `}`))
			if err != nil {
				t.Fatal(err)
			}
			if config.CatchUpSampleRate != tc.want || config.LiveSampleRate != .75 {
				t.Fatalf("independent official catch_up rate missing: %+v", config)
			}
		})
	}
}

func TestPredictionCatchUpDelayUsesOfficialDynamicConfig(t *testing.T) {
	for _, tc := range []struct {
		name, hash, configs string
		want                time.Duration
	}{
		{"literal", "none", `{"2158536":{"value":{"catch_up_delay_ms":125.5}}}`, 125500 * time.Microsecond},
		{"literal-before-hash", "djb2", `{"2158536":{"value":{"catch_up_delay_ms":10}},"2879006966":{"value":{"catch_up_delay_ms":99}}}`, 10 * time.Millisecond},
		{"hashed", "djb2", `{"2879006966":{"value":{"catch_up_delay_ms":99}}}`, 99 * time.Millisecond},
		{"missing", "none", `{}`, 0},
		{"negative", "none", `{"2158536":{"value":{"catch_up_delay_ms":-1}}}`, 0},
		{"wrong-type", "none", `{"2158536":{"value":{"catch_up_delay_ms":"100"}}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := `{"hash_used":"` + tc.hash + `","user":{"userID":"user","customIDs":{"account_id":"account"}},"dynamic_configs":` + tc.configs + `}`
			raw, _ := json.Marshal(map[string]string{"statsigPayload": inner})
			controls, err := parsePredictionControls(raw, predictionIdentity{UserID: "user", AccountID: "account"})
			if err != nil {
				t.Fatal(err)
			}
			if controls.CatchUpDelay != tc.want {
				t.Fatalf("official catch_up delay missing: %+v", controls)
			}
		})
	}
}

func TestPredictionCatchUpCapabilityIsAdvertisedOnlyByCodex(t *testing.T) {
	for _, backend := range []agentproto.Backend{"codex", "claude", "opencode"} {
		runtime := newBackendRuntime(Config{Backend: backend})
		raw, _ := json.Marshal(runtime.Capabilities())
		var capabilities map[string]bool
		_ = json.Unmarshal(raw, &capabilities)
		if capabilities["threadPredictionCatchUp"] != (backend == "codex") {
			t.Fatalf("backend=%s capabilities=%s", backend, raw)
		}
	}
}
