package orchestrator

import (
	"log"
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func (s *Service) activeSteerTarget(surface *state.SurfaceConsoleRecord) (*state.InstanceRecord, string, string, bool) {
	if surface == nil {
		log.Printf("diag steer.skip: reason=no_surface")
		return nil, "", "", false
	}
	inst := s.root.Instances[surface.AttachedInstanceID]
	if inst == nil {
		log.Printf("diag steer.skip: reason=no_instance surface=%s", surface.SurfaceSessionID)
		return nil, "", "", false
	}
	threadID := strings.TrimSpace(inst.ActiveThreadID)
	turnID := strings.TrimSpace(inst.ActiveTurnID)
	if threadID == "" || turnID == "" {
		log.Printf("diag steer.skip: reason=no_active_turn thread=%q turn=%q", threadID, turnID)
		return nil, "", "", false
	}
	if s.progress.isCompactTurn(inst.InstanceID, threadID, turnID) {
		log.Printf("diag steer.skip: reason=compacting thread=%s turn=%s", threadID, turnID)
		return nil, "", "", false
	}
	return inst, threadID, turnID, true
}
