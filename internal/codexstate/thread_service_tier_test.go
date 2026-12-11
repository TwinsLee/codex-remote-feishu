package codexstate

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexThreadServiceTierReadsLatestOwnedRolloutSettings(t *testing.T) {
	dbPath := createThreadCatalogTestDB(t)
	rollout := filepath.Join(t.TempDir(), "thread-1.jsonl")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE threads SET rollout_path = ?`, rollout); err != nil {
		t.Fatal(err)
	}
	catalog := NewSQLiteThreadCatalog(dbPath, SQLiteThreadCatalogOptions{})
	snapshot := func(owner, fields string) string {
		return `{"type":"event_msg","payload":{"type":"thread_settings_applied",` + owner + `"thread_settings":{"model":"test-model"` + fields + "}}}\n"
	}
	owned := `"thread_id":"thread-1",`
	fast := snapshot(owned, `,"service_tier":"priority"`)
	standard := snapshot(owned, "")
	foreign := snapshot(`"thread_id":"fork-parent",`, `,"service_tier":"flex"`)
	unattributed := snapshot("", `,"service_tier":"priority"`)
	for _, tc := range []struct{ name, data, tier string }{
		{"fast from earlier in the suffix", fast + `{"type":"response_item","payload":"` + strings.Repeat("x", 150<<10) + "\"}\n", "fast"},
		{"latest saved standard", fast + standard + `{"type":"event_msg"`, "default"},
		{"explicit null", fast + snapshot(owned, `,"service_tier":null`), "default"},
		{"foreign settings", fast + foreign, "fast"},
		{"unattributed settings following foreign owner", standard + unattributed + foreign, "default"},
		{"attributable legacy settings", foreign + unattributed, "fast"},
		{"only inherited settings", unattributed + foreign, ""},
		{"latest tier is unrecognized", fast + snapshot(owned, `,"service_tier":"future-tier"`), ""},
		{"no settings", `{"type":"turn_context","payload":{"service_tier":"priority"}}` + "\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(rollout, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := catalog.CodexThreadServiceTier("thread-1"); got != tc.tier {
				t.Fatalf("tier = %q, want %q", got, tc.tier)
			}
		})
	}
	if err := os.WriteFile(rollout, []byte(fast), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := catalog.CodexThreadServiceTier("thread-subagent"); got != "" {
		t.Fatalf("filtered thread resolved to %q", got)
	}
}
