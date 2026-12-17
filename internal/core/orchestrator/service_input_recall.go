package orchestrator

import (
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func (s *Service) unsentUserPrompt(surface *state.SurfaceConsoleRecord, item *state.QueueItemRecord) bool {
	binding := s.pendingRemoteBindingBySurface(surface.AttachedInstanceID, surface.SurfaceSessionID)
	return item.SourceKind == state.QueueItemSourceUser && surface.ActiveQueueItemID == item.ID &&
		binding != nil && binding.QueueItemID == item.ID && binding.CommandID == ""
}

// FilterUnsentInput runs under the daemon lock. An event that lost its
// reservation while the lock was released must never target the new owner.
func (s *Service) FilterUnsentInput(event eventcontract.Event, recalled map[string]bool) (bool, []eventcontract.Event) {
	ref := event.InputDispatch
	surface := s.root.Surfaces[event.SurfaceSessionID]
	if surface == nil || ref == nil || len(ref.QueueItemIDs) == 0 || surface.AttachedInstanceID != ref.InstanceID {
		return false, nil
	}
	key := ref.QueueItemIDs[0]
	item := surface.QueueItems[key]
	if item == nil {
		return false, nil
	}
	switch item.Status {
	case state.QueueItemDispatching:
		if !s.unsentUserPrompt(surface, item) {
			return false, nil
		}
		if !recalled[key] {
			return true, nil
		}
		s.discardRecalledSources(surface, item)
		return false, s.closeUnsentQueueItem(surface, item, state.QueueItemDiscarded, nil, true)
	case state.QueueItemShellCommanding:
		binding := s.pendingShellBinding(key)
		if binding == nil || binding.InstanceID != ref.InstanceID || binding.CommandID != "" {
			return false, nil
		}
		if !recalled[key] {
			return true, nil
		}
		s.clearPendingShell(key)
		s.discardRecalledSources(surface, item)
	case state.QueueItemSteering:
		binding := s.pendingSteerBinding(key)
		if binding == nil || binding.InstanceID != ref.InstanceID || binding.CommandID != "" || event.Command == nil {
			return false, nil
		}
		if len(recalled) == 0 {
			return true, nil
		}
		// A /steerall batch can contain both live and recalled messages.
		// Rebuild inputs and ACK ownership from only surviving entries.
		var ids []string
		var inputs []agentproto.Input
		for _, id := range ref.QueueItemIDs {
			candidate := surface.QueueItems[id]
			if candidate == nil || candidate.Status != state.QueueItemSteering {
				continue
			}
			if recalled[id] {
				s.discardRecalledSources(surface, candidate)
				continue
			}
			ids = append(ids, id)
			inputs = append(inputs, queueItemSteerInputs(candidate)...)
		}
		s.clearPendingSteer(key)
		if len(ids) > 0 {
			first := surface.QueueItems[ids[0]]
			binding.QueueItemID = first.ID
			binding.QueueItemIDs = ids
			binding.QueueIndex = binding.QueueIndices[first.ID]
			binding.SourceMessageID = first.SourceMessageID
			ref.QueueItemIDs = ids
			s.bindPendingSteer(first.ID, binding)
			event.Command.Origin.MessageID = first.SourceMessageID
			event.Command.Prompt.Inputs = inputs
			return true, nil
		}
		if binding.OwnerCardMessageID != "" {
			return false, []eventcontract.Event{steerAllNoopOwnerCardEvent(surface.SurfaceSessionID, binding.OwnerCardMessageID)}
		}
	default:
		return false, nil
	}
	return false, append(s.dispatchNext(surface), s.finishSurfaceAfterWork(surface)...)
}

// Another reaction can enter while a read is pending. Bind the actual
// reserved item instead of selecting an arbitrary unbound command.
func (s *Service) BindQueuedActionCommand(ref *eventcontract.InputDispatchRef, command *agentproto.Command) bool {
	if ref == nil || len(ref.QueueItemIDs) == 0 || command == nil {
		return false
	}
	id := ref.QueueItemIDs[0]
	switch command.Kind {
	case agentproto.CommandTurnSteer:
		b := s.pendingSteerBinding(id)
		if b == nil || b.InstanceID != ref.InstanceID || b.CommandID != "" || b.TurnID != command.Target.TurnID {
			return false
		}
		b.CommandID = command.CommandID
	case agentproto.CommandThreadShellCommand:
		b := s.pendingShellBinding(id)
		if b == nil || b.InstanceID != ref.InstanceID || b.CommandID != "" || b.TurnID != command.Target.TurnID {
			return false
		}
		b.CommandID = command.CommandID
	default:
		return false
	}
	return true
}

func (s *Service) discardRecalledSources(surface *state.SurfaceConsoleRecord, item *state.QueueItemRecord) {
	item.Status = state.QueueItemDiscarded
	ids := queueItemSourceMessageIDs(item)
	s.markImagesForMessages(surface, ids, state.ImageDiscarded)
	s.markFilesForMessages(surface, ids, state.FileDiscarded)
}
