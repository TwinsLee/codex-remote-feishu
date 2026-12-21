package wrapper

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

type predictionCatchUpMarkers struct {
	AutomationKind json.RawMessage `json:"automationKind"`
	Trigger        string          `json:"trigger"`
	TurnTrigger    string          `json:"turnTrigger"`
	ThreadSource   string          `json:"threadSource"`
}

func (m predictionCatchUpMarkers) automated() bool {
	if len(m.AutomationKind) != 0 && string(m.AutomationKind) != "null" && string(m.AutomationKind) != `""` {
		return true
	}
	for _, trigger := range []string{m.Trigger, m.TurnTrigger, m.ThreadSource} {
		if strings.HasPrefix(trigger, "automation_heartbeat_") || strings.HasPrefix(trigger, "automation_cron_") {
			return true
		}
		switch trigger {
		case "automation", "heartbeat", "cron", "automationHeartbeat", "automationCron", "automation_heartbeat", "automation_cron":
			return true
		}
	}
	return false
}

type predictionCatchUpTurn struct {
	ID     string                   `json:"id"`
	Status string                   `json:"status"`
	Meta   predictionCatchUpMarkers `json:"metadata"`
	predictionCatchUpMarkers
}

type predictionCatchUpThread struct {
	ID                 string                   `json:"id"`
	Source             string                   `json:"source"`
	ForkedFromID       string                   `json:"forkedFromId"`
	ParentThreadID     string                   `json:"parentThreadId"`
	AttachedToThreadID string                   `json:"attachedToThreadId"`
	CanAcceptInput     *bool                    `json:"canAcceptDirectInput"`
	Ephemeral          *bool                    `json:"ephemeral"`
	Path               string                   `json:"path"`
	Meta               predictionCatchUpMarkers `json:"metadata"`
	Extra              predictionCatchUpMarkers `json:"extra"`
	Status             struct {
		Type string `json:"type"`
	} `json:"status"`
	predictionCatchUpMarkers
}

func (t predictionCatchUpThread) eligible(threadID string) bool {
	if t.ID != threadID || t.Status.Type != "idle" || t.Ephemeral == nil || *t.Ephemeral ||
		t.ForkedFromID != "" || t.ParentThreadID != "" || t.AttachedToThreadID != "" || strings.TrimSpace(t.Path) == "" ||
		(t.CanAcceptInput != nil && !*t.CanAcceptInput) ||
		t.automated() || t.Meta.automated() || t.Extra.automated() {
		return false
	}
	switch t.Source {
	case "appServer", "cli", "exec", "vscode":
		return true
	default:
		return false
	}
}

func (r *codexBackendRuntime) resolveCatchUpPredictionTurn(job *predictionJob, request agentproto.Command, resume json.RawMessage, expectedSource string) string {
	threadID := request.Target.ThreadID
	var resumed struct {
		Thread predictionCatchUpThread `json:"thread"`
		predictionCatchUpMarkers
	}
	if json.Unmarshal(resume, &resumed) != nil || resumed.automated() || !resumed.Thread.eligible(threadID) {
		return ""
	}
	raw, err := r.predictionRPC(job.ctx, job.frames, "thread/turns/list", map[string]any{
		"threadId": threadID, "limit": 1, "itemsView": "notLoaded", "sortDirection": "desc",
	})
	if err != nil {
		return ""
	}
	var history struct {
		Data []predictionCatchUpTurn `json:"data"`
	}
	if json.Unmarshal(raw, &history) != nil || len(history.Data) != 1 {
		return ""
	}
	turn := history.Data[0]
	if turn.ID == "" || turn.ID != strings.TrimSpace(turn.ID) || turn.automated() || turn.Meta.automated() {
		return ""
	}
	switch turn.Status {
	case "completed", "interrupted", "failed":
	default:
		return ""
	}
	if expectedSource != "" && expectedSource != turn.ID {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.predictions.jobs[request.CommandID] != job || job.ctx.Err() != nil || job.sourceStale {
		return ""
	}
	job.command.Prediction.SourceTurnID = turn.ID
	if cached, ok := r.predictions.results[threadID]; ok && cached.result.SourceTurnID != turn.ID {
		delete(r.predictions.results, threadID)
	}
	return turn.ID
}

func waitCatchUpPredictionDelay(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type predictionCachedResult struct {
	principal predictionIdentity
	result    agentproto.PredictionResult
}

func (r *codexBackendRuntime) cachePredictionResultLocked(job *predictionJob, result agentproto.PredictionResult) {
	r.predictions.results[job.command.Target.ThreadID] = predictionCachedResult{principal: job.principal, result: result}
}

func (r *codexBackendRuntime) clearPredictionResultsForJob(job *predictionJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.predictions.jobs[job.command.CommandID] == job && job.ctx.Err() == nil &&
		samePredictionPrincipal(r.predictionAccount.principal, job.principal) {
		clear(r.predictions.results)
	}
}

func predictionEmptyResult(command agentproto.Command) agentproto.Event {
	return agentproto.Event{Kind: agentproto.EventThreadPredictionResult, CommandID: command.CommandID,
		ThreadID: command.Target.ThreadID, Prediction: &agentproto.PredictionResult{SourceTurnID: command.Prediction.SourceTurnID}}
}

// A completed sample is reusable by catch-up regardless of its generation trigger.
func reusablePredictionResult(job *predictionJob, event agentproto.Event) bool {
	return event.ErrorMessage == "" && event.Prediction != nil && !event.Prediction.Unsupported &&
		event.ThreadID == job.command.Target.ThreadID && event.Prediction.SourceTurnID == job.command.Prediction.SourceTurnID &&
		event.Prediction.SourceTurnID != "" && !job.sourceStale
}

func (r *codexBackendRuntime) publishCatchUpPredictionLocked(relayCtx context.Context, job *predictionJob, sender relayEventSender, result agentproto.PredictionResult, outcome, reason string) {
	event := predictionEmptyResult(job.command)
	event.Prediction = &result
	r.watchPredictionPreferenceLocked(relayCtx, job.preference, sender)
	published := sender.SendEvents([]agentproto.Event{event}) == nil && predictionHasSuggestion(event)
	r.endPredictionJobLocked(job, published, outcome, reason)
}

func (r *codexBackendRuntime) observePredictionTurnLocked(event agentproto.Event) {
	if r.predictions == nil || event.Kind != agentproto.EventTurnStarted || event.ThreadID == "" ||
		event.TurnID == "" || event.TrafficClass == agentproto.TrafficClassInternalHelper {
		return
	}
	delete(r.predictions.results, event.ThreadID)
	for _, job := range r.predictions.jobs {
		if job.command.Target.ThreadID == event.ThreadID && (job.command.Prediction.SourceTurnID != event.TurnID ||
			job.command.Prediction.GenerationTrigger == agentproto.PredictionTriggerCatchUp) {
			job.sourceStale = true
		}
	}
	r.stopIdlePredictionPreferenceWatchLocked()
}
