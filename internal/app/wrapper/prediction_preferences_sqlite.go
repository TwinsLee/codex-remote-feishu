package wrapper

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
)

func readPredictionDesktopSQLiteState(path string, principal predictionIdentity) ([]byte, error) {
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	path = filepath.ToSlash(path)
	if volume != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {"ro"}}.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return nil, err
	}
	if version != 1 {
		return nil, predictionPreferenceReadError("unsupported desktop prediction settings version")
	}
	ownerScope := "electron-owner-atoms:" + predictionDesktopOwner(principal)
	rows, err := tx.Query(`SELECT scope,key,value FROM settings
WHERE (scope='global' AND key IN (?,?,?)) OR scope IN (?,?)`,
		"electron-renderer-content-owner", ownerScope, "electron-persisted-atom-state", ownerScope, "atom")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	state := map[string]json.RawMessage{}
	scoped := map[string]map[string]json.RawMessage{}
	for rows.Next() {
		var rawScope, rawKey, rawValue any
		if err := rows.Scan(&rawScope, &rawKey, &rawValue); err != nil {
			return nil, err
		}
		scope, scopeOK := rawScope.(string)
		key, keyOK := rawKey.(string)
		value, valueOK := rawValue.(string)
		if !scopeOK || !keyOK || !valueOK {
			return nil, predictionPreferenceReadError("invalid desktop prediction settings row")
		}
		if !json.Valid([]byte(value)) {
			return nil, predictionPreferenceReadError("invalid desktop prediction settings JSON")
		}
		if scope == "global" {
			state[key] = json.RawMessage(value)
			continue
		}
		if scope == "atom" {
			scope = "electron-persisted-atom-state"
		}
		if scoped[scope] == nil {
			scoped[scope] = map[string]json.RawMessage{}
		}
		scoped[scope][key] = json.RawMessage(value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Desktop replaces the entire global container whenever a scope has rows.
	for scope, values := range scoped {
		state[scope], err = json.Marshal(values)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(state)
}
