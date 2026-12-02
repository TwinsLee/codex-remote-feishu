package wrapper

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

const predictionSQLiteTestOwner = "18a3a92bb0134a5ce9b9a08f0490f5b4d7e88d1ad612692bebd414b9c8259e8e"

type predictionSQLiteTestRow struct{ scope, key, value string }

func newPredictionSQLiteTestDB(t *testing.T, home string, rows ...predictionSQLiteTestRow) *sql.DB {
	t.Helper()
	path := filepath.Join(home, ".codex-global-state.sqlite")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range []string{
		`CREATE TABLE settings(scope TEXT NOT NULL,key TEXT NOT NULL,value TEXT NOT NULL,PRIMARY KEY(scope,key)) WITHOUT ROWID`,
		`PRAGMA user_version=1`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO settings(scope,key,value) VALUES(?,?,?)`, row.scope, row.key, row.value); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestPredictionDesktopSQLitePreferencesPreservePrecedence(t *testing.T) {
	ownerScope := "electron-owner-atoms:" + predictionSQLiteTestOwner
	marker := predictionSQLiteTestRow{"global", "electron-renderer-content-owner", `"` + predictionSQLiteTestOwner + `"`}
	for _, tc := range []struct {
		name                  string
		rows                  []predictionSQLiteTestRow
		wantOwner, wantLegacy string
		configured            *bool
		wantAllowed           bool
	}{
		{"owner false", []predictionSQLiteTestRow{marker, {"global", ownerScope, `{}`}, {ownerScope, desktopPredictionSetting, `false`}, {"atom", desktopPredictionSetting, `true`}}, "false", "<nil>", nil, false},
		{"owner true", []predictionSQLiteTestRow{marker, {ownerScope, desktopPredictionSetting, `true`}, {"atom", desktopPredictionSetting, `false`}}, "true", "<nil>", predictionSQLiteBool(false), true},
		{"invalid owner atom skips legacy", []predictionSQLiteTestRow{marker, {ownerScope, desktopPredictionSetting, `"false"`}, {"atom", desktopPredictionSetting, `false`}}, "<nil>", "<nil>", nil, true},
		{"legacy scope", []predictionSQLiteTestRow{{"global", "electron-persisted-atom-state", `{}`}, {"atom", desktopPredictionSetting, `false`}}, "<nil>", "false", nil, false},
		{"global owner container", []predictionSQLiteTestRow{marker, {"global", ownerScope, `{"composer-predictions-enabled":false}`}}, "false", "<nil>", nil, false},
		{"global legacy container", []predictionSQLiteTestRow{{"global", "electron-persisted-atom-state", `{"composer-predictions-enabled":false}`}}, "<nil>", "false", nil, false},
		{"any owner row replaces global container", []predictionSQLiteTestRow{marker, {"global", ownerScope, `{"composer-predictions-enabled":false}`}, {ownerScope, "unrelated", `true`}, {"atom", desktopPredictionSetting, `true`}}, "<nil>", "true", nil, true},
		{"any legacy row replaces global container", []predictionSQLiteTestRow{{"global", "electron-persisted-atom-state", `{"composer-predictions-enabled":false}`}, {"atom", "unrelated", `true`}}, "<nil>", "<nil>", nil, true},
		{"configured false overrides legacy true", []predictionSQLiteTestRow{{"atom", desktopPredictionSetting, `true`}}, "<nil>", "true", predictionSQLiteBool(false), false},
		{"configured true overrides legacy false", []predictionSQLiteTestRow{{"atom", desktopPredictionSetting, `false`}}, "<nil>", "false", predictionSQLiteBool(true), true},
		{"owner container without marker is ignored", []predictionSQLiteTestRow{{ownerScope, desktopPredictionSetting, `false`}}, "<nil>", "<nil>", nil, true},
		{"registry default", nil, "<nil>", "<nil>", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			newPredictionSQLiteTestDB(t, home, tc.rows...)
			pref, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"})
			if err != nil {
				t.Fatal(err)
			}
			format := func(value *bool) string {
				if value == nil {
					return "<nil>"
				}
				return fmt.Sprint(*value)
			}
			if format(pref.owner) != tc.wantOwner || format(pref.legacy) != tc.wantLegacy {
				t.Fatalf("got owner=%s legacy=%s, want owner=%s legacy=%s", format(pref.owner), format(pref.legacy), tc.wantOwner, tc.wantLegacy)
			}
			if got := (predictionPreferenceState{configured: tc.configured}).allows(pref); got != tc.wantAllowed {
				t.Fatalf("allowed=%t, want %t", got, tc.wantAllowed)
			}
		})
	}
}

func predictionSQLiteBool(value bool) *bool { return &value }

func TestPredictionDesktopSQLiteOverridesStaleJSON(t *testing.T) {
	home := filepath.Join(t.TempDir(), "desktop ?#% state")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	newPredictionSQLiteTestDB(t, home, predictionSQLiteTestRow{"atom", desktopPredictionSetting, `true`})
	if err := os.WriteFile(filepath.Join(home, ".codex-global-state.json"), []byte(`{"electron-persisted-atom-state":{"composer-predictions-enabled":false}}`), 0600); err != nil {
		t.Fatal(err)
	}
	pref, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"})
	if err != nil || pref.legacy == nil || !*pref.legacy {
		t.Fatalf("native choice did not override stale JSON: %#v, %v", pref, err)
	}
}

func TestPredictionDesktopSQLiteReadsCompatibleSettingsSchema(t *testing.T) {
	home := t.TempDir()
	db := newPredictionSQLiteTestDB(t, home)
	for _, statement := range []string{
		`DROP TABLE settings`,
		`CREATE TABLE settings(scope TEXT,key TEXT,value TEXT,extra TEXT)`,
		`INSERT INTO settings(scope,key,value) VALUES('atom','composer-predictions-enabled','false')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	pref, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"})
	if err != nil || pref.legacy == nil || *pref.legacy {
		t.Fatalf("query-compatible native settings were rejected: %#v, %v", pref, err)
	}
}

func TestPredictionDesktopSQLiteAccountSwitchRetainsEachOwnerChoice(t *testing.T) {
	first := predictionIdentity{UserID: "user", AccountID: "account"}
	for _, scenario := range []struct {
		name, owner string
		second      predictionIdentity
	}{
		{"different account", "60241a0b5c229f7fb0e14f6bdaf336ab27a03329a4f0c0aadbac8a0633d66136", predictionIdentity{UserID: "user", AccountID: "account-other"}},
		{"different user", "456829a5e1159737db8100ce13cc9706c6ffb4531f78ffa2e7040ad0ef165d17", predictionIdentity{UserID: "user-other", AccountID: "account"}},
		{"different user and account", "5822a492b61aaeed36f79d91aa96c1579cfbfee233b8635ebad40149aad39e04", predictionIdentity{UserID: "user-other", AccountID: "account-other"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			db := newPredictionSQLiteTestDB(t, home,
				predictionSQLiteTestRow{"global", "electron-renderer-content-owner", `"` + predictionSQLiteTestOwner + `"`},
				predictionSQLiteTestRow{"electron-owner-atoms:" + predictionSQLiteTestOwner, desktopPredictionSetting, `false`},
				predictionSQLiteTestRow{"electron-owner-atoms:" + scenario.owner, desktopPredictionSetting, `true`},
			)
			for _, step := range []struct {
				name, owner      string
				principal, stale predictionIdentity
				want             bool
			}{
				{"first account", predictionSQLiteTestOwner, first, scenario.second, false},
				{"switch to second", scenario.owner, scenario.second, first, true},
				{"switch back to first", predictionSQLiteTestOwner, first, scenario.second, false},
			} {
				t.Run(step.name, func(t *testing.T) {
					if _, err := db.Exec(`UPDATE settings SET value=? WHERE scope='global' AND key='electron-renderer-content-owner'`, `"`+step.owner+`"`); err != nil {
						t.Fatal(err)
					}
					pref, err := readPredictionDesktopPreferencesAt(home, step.principal)
					if err != nil || pref.owner == nil || *pref.owner != step.want {
						t.Fatalf("active account lost its retained choice: %#v, %v", pref, err)
					}
					if _, err := readPredictionDesktopPreferencesAt(home, step.stale); err == nil {
						t.Fatal("inactive account read another account's desktop setting")
					}
				})
			}
		})
	}
}

func TestPredictionDesktopSQLiteRejectsUnverifiedStorageWithoutJSONFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []predictionSQLiteTestRow
		sql  string
	}{
		{"other principal", []predictionSQLiteTestRow{{"global", "electron-renderer-content-owner", `"other"`}}, ""},
		{"malformed marker", []predictionSQLiteTestRow{{"global", "electron-renderer-content-owner", `true`}}, ""},
		{"malformed JSON", []predictionSQLiteTestRow{{"atom", desktopPredictionSetting, `not-json`}}, ""},
		{"malformed owner container", []predictionSQLiteTestRow{{"global", "electron-renderer-content-owner", `"` + predictionSQLiteTestOwner + `"`}, {"global", "electron-owner-atoms:" + predictionSQLiteTestOwner, `[]`}}, ""},
		{"malformed legacy container", []predictionSQLiteTestRow{{"global", "electron-persisted-atom-state", `[]`}}, ""},
		{"unsupported version", nil, `PRAGMA user_version=2`},
		{"unversioned", nil, `PRAGMA user_version=0`},
		{"missing table", nil, `DROP TABLE settings`},
		{"unsupported schema", nil, `ALTER TABLE settings RENAME COLUMN value TO payload`},
		{"blob value", nil, `INSERT INTO settings(scope,key,value) VALUES('atom','composer-predictions-enabled',CAST('true' AS BLOB))`},
		{"blob key", nil, `INSERT INTO settings(scope,key,value) VALUES('atom',CAST('composer-predictions-enabled' AS BLOB),'true')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			db := newPredictionSQLiteTestDB(t, home, tc.rows...)
			if tc.sql != "" {
				if _, err := db.Exec(tc.sql); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(home, ".codex-global-state.json"), []byte(`{"electron-persisted-atom-state":{"composer-predictions-enabled":true}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"}); err == nil {
				t.Fatal("unverified native storage allowed a stale JSON fallback")
			}
		})
	}
}

func TestPredictionDesktopSQLiteReadsCommittedWALWithoutChangingStorage(t *testing.T) {
	home := t.TempDir()
	db := newPredictionSQLiteTestDB(t, home, predictionSQLiteTestRow{"atom", desktopPredictionSetting, `false`})
	for _, statement := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA wal_autocheckpoint=0`, `UPDATE settings SET value='true' WHERE scope='atom' AND key='composer-predictions-enabled'`} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, ".codex-global-state.sqlite")
	before := map[string][]byte{}
	for _, name := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = data
	}
	for range 2 {
		pref, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"})
		if err != nil || pref.legacy == nil || !*pref.legacy {
			t.Fatalf("committed WAL preference not visible: %#v, %v", pref, err)
		}
	}
	for name, want := range before {
		got, err := os.ReadFile(name)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("reading preferences modified %s: %v", filepath.Base(name), err)
		}
	}
}

func TestPredictionDesktopAbsentSQLiteDoesNotCreateStorage(t *testing.T) {
	home := t.TempDir()
	if _, err := readPredictionDesktopPreferencesAt(home, predictionIdentity{UserID: "user", AccountID: "account"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("reading absent preferences created storage: %v, %v", entries, err)
	}
}
