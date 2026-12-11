package wrapper

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

func TestPredictionDesktopWatchRetriesSQLiteReadFailure(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		badValue string
		attempts int32
		recover  bool
		wantLog  string
	}{
		{name: "recovers between failures", badValue: "invalid JSON", recover: true, wantLog: "invalid desktop prediction settings JSON"},
		{name: "persistent read failure", badValue: "invalid JSON", attempts: 2, wantLog: "invalid desktop prediction settings JSON"},
		{name: "setting off", badValue: "false", attempts: 1, wantLog: "desktop prediction setting is off"},
		{name: "principal mismatch", badValue: `"other-principal"`, attempts: 1, wantLog: "desktop prediction settings belong to another principal"},
		{name: "known setting unavailable", attempts: 2, wantLog: "owner-specific desktop prediction setting is unavailable"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			ownerScope := "electron-owner-atoms:" + predictionSQLiteTestOwner
			const ownerMarker = "electron-renderer-content-owner"
			db := newPredictionSQLiteTestDB(t, home,
				predictionSQLiteTestRow{"global", ownerMarker, `"` + predictionSQLiteTestOwner + `"`},
				predictionSQLiteTestRow{ownerScope, desktopPredictionSetting, `true`},
			)
			logs := capturePredictionPreferenceLogs(t)
			runtime, frames, events := predictionTimeoutFixture(t)
			var watching atomic.Bool
			var attempts atomic.Int32
			reads := make(chan error, 8)
			runtime.predictions.desktopPreferences = func(ctx context.Context, principal predictionIdentity) (predictionDesktopPreferences, error) {
				preferences, err := readPredictionDesktopPreferences(ctx, principal)
				if watching.Load() {
					attempts.Add(1)
					reads <- err
				}
				return preferences, err
			}
			sample := predictionTimeoutSample(t, runtime, frames)
			published := observeDesktopPreferenceSample(t, runtime, sample, "turn")
			if !slices.ContainsFunc(published.Events, hasPredictionCandidate) {
				t.Fatalf("expected published suggestion: %#v", published.Events)
			}
			setAtom := func(value string) {
				t.Helper()
				if _, err := db.Exec(`UPDATE settings SET value=? WHERE scope=? AND key=?`, value, ownerScope, desktopPredictionSetting); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario.name {
			case "principal mismatch":
				if _, err := db.Exec(`UPDATE settings SET value=? WHERE scope='global' AND key=?`, scenario.badValue, ownerMarker); err != nil {
					t.Fatal(err)
				}
			case "known setting unavailable":
				if _, err := db.Exec(`DELETE FROM settings WHERE scope=? AND key=?`, ownerScope, desktopPredictionSetting); err != nil {
					t.Fatal(err)
				}
			default:
				setAtom(scenario.badValue)
			}
			watching.Store(true)
			if scenario.recover {
				for range 2 {
					waitPredictionPreferenceRead(t, reads, events.events, true)
					setAtom("true")
					waitPredictionPreferenceRead(t, reads, events.events, false)
					setAtom(scenario.badValue)
				}
				setAtom("false")
			}
			select {
			case batch := <-events.events:
				if len(batch) != 1 || batch[0].Kind != agentproto.EventThreadPredictionInvalidated {
					t.Fatalf("unexpected desktop preference event: %#v", batch)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("desktop preference watch did not invalidate the published suggestion")
			}
			wantAttempts := scenario.attempts
			if scenario.recover {
				wantAttempts = 5
			}
			if got := attempts.Load(); got != wantAttempts {
				t.Fatalf("suggestion invalidated after %d polls, want %d", got, wantAttempts)
			}
			if got := logs.String(); !strings.Contains(got, scenario.wantLog) {
				t.Fatalf("expected reason %q in wrapper log: %q", scenario.wantLog, got)
			}
			if got, badValue := logs.String(), strings.Trim(scenario.badValue, `"`); strings.Contains(got, predictionSQLiteTestOwner) || (badValue != "" && strings.Contains(got, badValue)) {
				t.Fatalf("unexpected setting value in wrapper log: %q", got)
			}
		})
	}
}

func capturePredictionPreferenceLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	return &logs
}

func waitPredictionPreferenceRead(t *testing.T, reads <-chan error, events <-chan []agentproto.Event, wantErr bool) {
	t.Helper()
	select {
	case batch := <-events:
		t.Fatalf("suggestion invalidated before preference recovered: %#v", batch)
	case err := <-reads:
		if (err != nil) != wantErr {
			t.Fatalf("desktop preference read err = %v, want failure = %t", err, wantErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("desktop preference watch did not retry")
	}
}

func TestPredictionSampleSQLiteReadFailureKeepsPublishedSuggestion(t *testing.T) {
	runtime, frames, events, setEnabled, reply := startDesktopSettingSample(t)
	result, err := runtime.ObserveServer(reply)
	if err != nil || !slices.ContainsFunc(result.Events, hasPredictionCandidate) {
		t.Fatalf("expected earlier published candidate: %#v, %v", result.Events, err)
	}
	request := predictionRequest()
	request.CommandID += ":next"
	request.Target.ThreadID = "next-thread"
	request.Prediction.SourceTurnID = "next-turn"
	runtime.HandlePrediction(context.Background(), request, frames, events)
	sample := predictionTimeoutSample(t, runtime, frames)
	path := filepath.Join(os.Getenv("CODEX_HOME"), ".codex-global-state.sqlite")
	if err := os.WriteFile(path, []byte("temporarily unreadable SQLite settings"), 0600); err != nil {
		t.Fatal(err)
	}
	result = observeDesktopPreferenceSample(t, runtime, sample, "next-turn")
	if len(result.Events) != 1 || result.Events[0].Kind != agentproto.EventThreadPredictionResult || result.Events[0].CommandID != request.CommandID || hasPredictionCandidate(result.Events[0]) {
		t.Fatalf("unverified sample should only complete its own command: %#v", result.Events)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	setEnabled(false)
	select {
	case batch := <-events.events:
		if len(batch) != 1 || batch[0].Kind != agentproto.EventThreadPredictionInvalidated {
			t.Fatalf("explicit opt-out did not revoke the earlier suggestion: %#v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("earlier published suggestion was no longer watched")
	}
}

func observeDesktopPreferenceSample(t *testing.T, runtime *codexBackendRuntime, sample map[string]any, turnID string) runtimeObserveResult {
	t.Helper()
	reply, err := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": turnID, "text": `{"suggestion":"native suggestion"}`}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.ObserveServer(reply)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPredictionDesktopSQLiteSettingOffCancelsNativeSample(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	ownerScope := "electron-owner-atoms:" + predictionSQLiteTestOwner
	db := newPredictionSQLiteTestDB(t, home,
		predictionSQLiteTestRow{"global", "electron-renderer-content-owner", `"` + predictionSQLiteTestOwner + `"`},
		predictionSQLiteTestRow{"global", ownerScope, `{}`},
		predictionSQLiteTestRow{ownerScope, desktopPredictionSetting, `true`},
	)
	runtime, frames, events := predictionTimeoutFixture(t)
	runtime.predictions.desktopPreferences = readPredictionDesktopPreferences
	sample := predictionTimeoutSample(t, runtime, frames)
	if _, err := db.Exec(`UPDATE settings SET value='false' WHERE scope=? AND key=?`, ownerScope, desktopPredictionSetting); err != nil {
		t.Fatal(err)
	}
	if cancel := predictionFrame(t, frames); cancel["method"] != "thread/sample/cancel" || cancel["params"].(map[string]any)["requestId"] != sample["id"] {
		t.Fatalf("SQLite opt-out did not cancel the active native sample: %#v", cancel)
	}
	select {
	case batch := <-events.events:
		if len(batch) != 1 || batch[0].Kind != agentproto.EventThreadPredictionInvalidated {
			t.Fatalf("expected invalidation after SQLite opt-out: %#v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SQLite opt-out did not invalidate the active prediction")
	}
	reply, err := json.Marshal(map[string]any{"id": sample["id"], "result": map[string]any{"sourceTurnId": "turn", "text": `{"suggestion":"native suggestion"}`}})
	if err != nil {
		t.Fatal(err)
	}
	observed, err := runtime.ObserveServer(reply)
	if err != nil || slices.ContainsFunc(observed.Events, hasPredictionCandidate) {
		t.Fatalf("canceled native sample published a candidate: %#v, %v", observed.Events, err)
	}
}
