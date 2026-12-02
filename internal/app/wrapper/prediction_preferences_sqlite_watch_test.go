package wrapper

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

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
