package wrapper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"modernc.org/sqlite"
)

const desktopPredictionSetting = "composer-predictions-enabled"

// These diagnostic strings are independent of the settings contents and paths.
type predictionPreferenceReadError string

func (e predictionPreferenceReadError) Error() string { return string(e) }

const errPredictionPreferencePrincipalMismatch = predictionPreferenceReadError("desktop prediction settings belong to another principal")

func isPredictionPreferenceReadFailure(err error) bool {
	return err != nil && !errors.Is(err, errPredictionPreferencePrincipalMismatch)
}

type predictionDesktopPreferences struct {
	owner  *bool
	legacy *bool
}

type predictionPreferenceState struct {
	principal    predictionIdentity
	configured   *bool
	requireOwner bool
}

func (p predictionPreferenceState) allows(pref predictionDesktopPreferences) bool {
	if pref.owner != nil {
		return *pref.owner
	}
	if p.configured != nil {
		return *p.configured
	}
	if pref.legacy != nil {
		return *pref.legacy
	}
	return true // Desktop setting registry default.
}

func (r *codexBackendRuntime) predictionPreferencesForJob(job *predictionJob, identity predictionIdentity) (*predictionPreferenceState, bool) {
	preferences, err := r.predictions.desktopPreferences(job.ctx, identity)
	if err != nil {
		logPredictionPreferenceReadError(job.ctx, "preparing sample", err)
		return nil, false
	}
	state := &predictionPreferenceState{principal: identity}
	if preferences.owner != nil {
		state.requireOwner = true
		return state, state.allows(preferences)
	}
	result, err := r.predictionRPC(job.ctx, job.frames, "config/read", map[string]any{"includeLayers": false})
	if err != nil {
		return nil, false
	}
	var response struct {
		Config *struct {
			Desktop map[string]json.RawMessage `json:"desktop"`
		} `json:"config"`
	}
	if json.Unmarshal(result, &response) != nil || response.Config == nil {
		return nil, false
	}
	state.configured = desktopPredictionBoolean(response.Config.Desktop[desktopPredictionSetting])
	return state, state.allows(preferences)
}

func (r *codexBackendRuntime) desktopPredictionAllowed(ctx context.Context, state *predictionPreferenceState) (bool, error) {
	if state == nil {
		return true, nil
	}
	preferences, err := r.predictions.desktopPreferences(ctx, state.principal)
	if err == nil && state.requireOwner && preferences.owner == nil {
		// A known owner value disappeared and we did not read its fallback.
		err = predictionPreferenceReadError("owner-specific desktop prediction setting is unavailable")
	}
	return err == nil && state.allows(preferences), err
}

type predictionPreferenceWatch struct {
	stop        context.CancelFunc
	invalidated bool
	published   bool
}

// Desktop clears an in-flight or published prediction when its setting changes.
// Watch the persisted atom while a relay-visible suggestion or a cached result may exist. Desktop
// loads the native config fallback into SettingsStore at startup, so polling
// for edits to the native config would introduce a different live behavior.
func (r *codexBackendRuntime) watchPredictionPreferenceLocked(relayCtx context.Context, preference *predictionPreferenceState, sender relayEventSender) {
	previous := r.predictions.preferenceWatch
	ctx, cancel := context.WithCancel(relayCtx)
	watch := &predictionPreferenceWatch{stop: cancel, published: previous != nil && previous.published}
	r.stopPredictionPreferenceWatchLocked()
	r.predictions.preferenceWatch = watch
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		retryPending := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			var readErr error
			if !watch.invalidated {
				allowed, err := r.desktopPredictionAllowed(ctx, preference)
				if ctx.Err() != nil {
					return
				}
				if allowed {
					retryPending = false
					continue
				}
				if isPredictionPreferenceReadFailure(err) && !retryPending {
					logPredictionPreferenceReadError(ctx, "watching setting, retrying on next poll", err)
					retryPending = true
					continue
				}
				readErr = err
			}
			r.mu.Lock()
			if r.predictions.preferenceWatch != watch || ctx.Err() != nil {
				r.mu.Unlock()
				return
			}
			if !watch.invalidated {
				logPredictionPreferenceInvalidation(ctx, readErr)
				r.cancelPredictionJobsLocked("preference")
				watch.invalidated = true
			}
			// SendEvents enqueues to the bounded relay outbox. Keep the notification
			// ordered before later samples, and retry if the connection queues are full.
			err := sender.SendEvents([]agentproto.Event{predictionPreferenceInvalidated()})
			if err == nil {
				r.stopPredictionPreferenceWatchLocked()
			}
			r.mu.Unlock()
			if err == nil {
				return
			}
		}
	}()
}

func (r *codexBackendRuntime) stopPredictionPreferenceWatchLocked() {
	if r.predictions != nil && r.predictions.preferenceWatch != nil {
		r.predictions.preferenceWatch.stop()
		r.predictions.preferenceWatch = nil
	}
}

func (r *codexBackendRuntime) stopIdlePredictionPreferenceWatchLocked() {
	watch := r.predictions.preferenceWatch
	if watch == nil || watch.published || watch.invalidated || len(r.predictions.results) != 0 {
		return
	}
	for _, job := range r.predictions.jobs {
		if job.sampled {
			return
		}
	}
	r.stopPredictionPreferenceWatchLocked()
}

func (r *codexBackendRuntime) endPredictionJobLocked(job *predictionJob, published bool, outcome, reason string) {
	job.cancel()
	delete(r.predictions.jobs, job.command.CommandID)
	if watch := r.predictions.preferenceWatch; watch != nil && published {
		watch.published = true
	}
	r.stopIdlePredictionPreferenceWatchLocked()
	job.logResult(outcome, reason)
}

func predictionHasSuggestion(event agentproto.Event) bool {
	return event.Prediction != nil && event.Prediction.Suggestion != ""
}

func (r *codexBackendRuntime) invalidatePredictionPreferenceLocked() agentproto.Event {
	r.cancelPredictionJobsLocked("preference")
	r.stopPredictionPreferenceWatchLocked()
	return predictionPreferenceInvalidated()
}

func predictionPreferenceInvalidated() agentproto.Event {
	return agentproto.Event{Kind: agentproto.EventThreadPredictionInvalidated}
}

func logPredictionPreferenceInvalidation(ctx context.Context, err error) {
	if err == nil {
		if ctx.Err() == nil {
			log.Print("wrapper: invalidating prediction suggestion because the desktop prediction setting is off")
		}
		return
	}
	logPredictionPreferenceReadError(ctx, "invalidating suggestion after preference check", err)
}

func logPredictionPreferenceReadError(ctx context.Context, operation string, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	var inspectionErr predictionPreferenceReadError
	var sqliteErr *sqlite.Error
	var errno syscall.Errno
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var cause string
	switch {
	case errors.As(err, &inspectionErr):
		cause = inspectionErr.Error()
	case errors.As(err, &sqliteErr):
		code := sqliteErr.Code()
		description := sqlite.ErrorCodeString[code]
		if description == "" {
			description = sqlite.ErrorCodeString[code&0xff]
		}
		cause = fmt.Sprintf("SQLite code %d (%s)", code, description)
	case errors.As(err, &errno):
		cause = errno.Error()
	case errors.As(err, &syntaxErr):
		cause = fmt.Sprintf("invalid desktop prediction settings JSON at byte %d", syntaxErr.Offset)
	case errors.As(err, &typeErr):
		cause = fmt.Sprintf("unexpected desktop prediction settings JSON type at byte %d", typeErr.Offset)
	default:
		cause = fmt.Sprintf("desktop prediction settings read failed (%T)", err)
	}
	log.Printf("wrapper: prediction preference check (%s): %s", operation, cause)
}

func readPredictionDesktopPreferences(ctx context.Context, principal predictionIdentity) (predictionDesktopPreferences, error) {
	if err := ctx.Err(); err != nil {
		return predictionDesktopPreferences{}, err
	}
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return predictionDesktopPreferences{}, predictionPreferenceReadError("cannot resolve desktop settings directory")
		}
		codexHome = filepath.Join(home, ".codex")
	}
	return readPredictionDesktopPreferencesAt(codexHome, principal)
}

func readPredictionDesktopPreferencesAt(codexHome string, principal predictionIdentity) (predictionDesktopPreferences, error) {
	var raw []byte
	var err error
	path := filepath.Join(codexHome, ".codex-global-state.sqlite")
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		if statErr != nil {
			return predictionDesktopPreferences{}, statErr
		}
		raw, err = readPredictionDesktopSQLiteState(path, principal)
	} else {
		raw, err = os.ReadFile(filepath.Join(codexHome, ".codex-global-state.json"))
		if errors.Is(err, os.ErrNotExist) {
			return predictionDesktopPreferences{}, nil
		}
	}
	if err != nil {
		return predictionDesktopPreferences{}, err
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(raw, &state); err != nil {
		return predictionDesktopPreferences{}, err
	}
	if marker := state["electron-renderer-content-owner"]; len(marker) != 0 && string(marker) != "null" {
		var activeOwner string
		if err := json.Unmarshal(marker, &activeOwner); err != nil {
			return predictionDesktopPreferences{}, err
		}
		if activeOwner != predictionDesktopOwner(principal) {
			return predictionDesktopPreferences{}, errPredictionPreferencePrincipalMismatch
		}
		if raw := state["electron-owner-atoms:"+activeOwner]; len(raw) != 0 {
			var atoms map[string]json.RawMessage
			if err := json.Unmarshal(raw, &atoms); err != nil {
				return predictionDesktopPreferences{}, err
			}
			if value, exists := atoms[desktopPredictionSetting]; exists {
				return predictionDesktopPreferences{owner: desktopPredictionBoolean(value)}, nil
			}
		}
	}
	var legacy map[string]json.RawMessage
	if raw := state["electron-persisted-atom-state"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return predictionDesktopPreferences{}, err
		}
	}
	return predictionDesktopPreferences{legacy: desktopPredictionBoolean(legacy[desktopPredictionSetting])}, nil
}

func predictionDesktopOwner(principal predictionIdentity) string {
	tuple, _ := json.Marshal([]string{principal.UserID, principal.AccountID})
	hash := sha256.Sum256(tuple)
	return hex.EncodeToString(hash[:])
}

func desktopPredictionBoolean(raw json.RawMessage) *bool {
	var enabled *bool
	if json.Unmarshal(raw, &enabled) != nil {
		return nil
	}
	return enabled
}
