package orchestrator

import (
	"strings"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
	"github.com/kxn/codex-remote-feishu/internal/debuglog"
)

type predictionCatchUpSelection struct {
	InstanceID, ThreadID, ActorUserID string
	ExpiresAt                         time.Time
}

type predictionCatchUpContext struct {
	SurfaceID, InstanceID, ThreadID, ActorUserID string
}

// Only an explicit existing-thread selection can create this transient intent.
func (s *Service) armPredictionCatchUp(surface *state.SurfaceConsoleRecord, threadID, actor string) []eventcontract.Event {
	threadID, actor = strings.TrimSpace(threadID), strings.TrimSpace(actor)
	if threadID == "" || actor == "" || !s.surfaceIsHeadless(surface) || s.surfaceBackend(surface) != agentproto.BackendCodex {
		return nil
	}
	target := predictionCatchUpSelection{InstanceID: surface.AttachedInstanceID, ThreadID: threadID, ActorUserID: actor}
	if pending := surface.PendingHeadless; pending != nil {
		if pending.ThreadID != threadID || pending.PrepareNewThread {
			return nil
		}
		target.InstanceID, target.ExpiresAt = pending.InstanceID, pending.ExpiresAt
	} else if surface.SelectedThreadID != threadID {
		return nil
	}
	if s.predictionCatchUpTargets == nil {
		s.predictionCatchUpTargets = make(map[string]predictionCatchUpSelection)
	}
	s.predictionCatchUpTargets[surface.SurfaceSessionID] = target
	return s.resumePredictionCatchUp(surface)
}

func (s *Service) resumePredictionCatchUp(surface *state.SurfaceConsoleRecord) []eventcontract.Event {
	target, ok := s.predictionCatchUpTargets[surface.SurfaceSessionID]
	if !ok {
		return nil
	}
	if pending := surface.PendingHeadless; pending != nil {
		if pending.InstanceID != target.InstanceID || pending.ThreadID != target.ThreadID {
			delete(s.predictionCatchUpTargets, surface.SurfaceSessionID)
		}
		return nil
	}
	delete(s.predictionCatchUpTargets, surface.SurfaceSessionID)
	if (!target.ExpiresAt.IsZero() && !s.now().Before(target.ExpiresAt)) || surface.AttachedInstanceID != target.InstanceID || surface.SelectedThreadID != target.ThreadID {
		debuglog.PredictionResult(agentproto.PredictionTriggerCatchUp, target.ThreadID, "", "", time.Time{}, "skipped", "stale_target")
		return nil
	}
	inst := s.root.Instances[target.InstanceID]
	if inst == nil || !inst.CapabilitiesDeclared || !inst.Capabilities.ThreadPrediction || !inst.Capabilities.ThreadPredictionCatchUp || s.predictionUnsupported[target.InstanceID] {
		debuglog.PredictionResult(agentproto.PredictionTriggerCatchUp, target.ThreadID, "", "", time.Time{}, "skipped", "capability")
		return nil
	}
	p := &predictionRecord{ID: "prediction:" + s.nextAgentCommandID(), SurfaceID: surface.SurfaceSessionID,
		InstanceID: target.InstanceID, ThreadID: target.ThreadID, ActorUserID: target.ActorUserID,
		GenerationTrigger: agentproto.PredictionTriggerCatchUp, Pending: true}
	if current, reason := s.checkPredictionTarget(p); !current {
		p.logSkip(reason)
		return nil
	}
	if s.predictions == nil {
		s.predictions = make(map[string]*predictionRecord)
	}
	s.predictions[p.SurfaceID] = p
	return []eventcontract.Event{predictionCommandEvent(p, agentproto.CommandThreadPredictionRequest, p.ID)}
}

func predictionCatchUpInputClean(surface *state.SurfaceConsoleRecord) bool {
	if surface.PendingTextInput != nil {
		return false
	}
	for _, image := range surface.StagedImages {
		if image != nil && image.State == state.ImageStaged {
			return false
		}
	}
	for _, file := range surface.StagedFiles {
		if file != nil && file.State == state.FileStaged {
			return false
		}
	}
	return true
}

func (s *Service) markPredictionCatchUpShown(p *predictionRecord) bool {
	key := predictionCatchUpContext{p.SurfaceID, p.InstanceID, p.ThreadID, p.ActorUserID}
	if s.predictionCatchUpShown[key] == p.SourceTurnID {
		return false
	}
	if s.predictionCatchUpShown == nil {
		s.predictionCatchUpShown = make(map[predictionCatchUpContext]string)
	}
	s.predictionCatchUpShown[key] = p.SourceTurnID
	return true
}

func (s *Service) clearPredictionCatchUpHistory(instanceID string) {
	for surfaceID, target := range s.predictionCatchUpTargets {
		if target.InstanceID == instanceID {
			delete(s.predictionCatchUpTargets, surfaceID)
		}
	}
	for key := range s.predictionCatchUpShown {
		if key.InstanceID == instanceID {
			delete(s.predictionCatchUpShown, key)
		}
	}
}
