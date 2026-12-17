package daemon

import (
	"context"
	"log"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func (a *App) knownFeishuRecall(gateway, id string) bool {
	checker, ok := a.gateway.(feishu.MessageRecallChecker)
	return ok && id != "" && checker.MessageRecalled(context.Background(), gateway, id, false)
}

// A waited prompt checks once before displaying THINKING. After that,
// including after the reaction request, consult only local recall evidence.
// Never wait on Feishu with a.mu held, nor start a second dispatch worker.
func (a *App) allowInputDispatchLocked(e eventcontract.Event) bool {
	checker, ok := a.gateway.(feishu.MessageRecallChecker)
	if !ok {
		return true
	}
	ref := e.InputDispatch
	surface := a.service.Surface(e.SurfaceSessionID)
	if surface == nil || surface.AttachedInstanceID != ref.InstanceID {
		return false
	}
	bot := surface.GatewayID
	recalled := map[string]bool{}
	type source struct{ itemID, messageID string }
	var verify []source
	for _, id := range ref.QueueItemIDs {
		item := surface.QueueItems[id]
		if item == nil || item.SourceKind != state.QueueItemSourceUser {
			continue
		}
		starting := e.PendingInput != nil && e.PendingInput.TypingOn
		steering := e.Command != nil && (item.Status == state.QueueItemSteering || item.Status == state.QueueItemShellCommanding)
		if ref.Waited && (starting || steering) && item.SourceMessageID != "" {
			verify = append(verify, source{id, item.SourceMessageID})
			for _, extra := range item.SourceMessageIDs {
				if extra != "" && extra != item.SourceMessageID {
					verify = append(verify, source{id, extra})
				}
			}
		}
	}
	if len(verify) > 0 && !a.shuttingDown {
		// Copy IDs before unlocking. A callback can remove entries during a GET.
		ctx, cancel := context.WithTimeout(context.Background(), feishu.RecallLookupTimeout)
		a.mu.Unlock()
		for _, target := range verify {
			if ctx.Err() != nil {
				break
			}
			if !recalled[target.itemID] && checker.MessageRecalled(ctx, bot, target.messageID, true) {
				recalled[target.itemID] = true
			}
		}
		cancel()
		a.mu.Lock()
		if a.service.Surface(e.SurfaceSessionID) != surface || surface.GatewayID != bot || surface.AttachedInstanceID != ref.InstanceID {
			return false
		}
	}
	if a.shuttingDown {
		return false
	}
	for _, id := range ref.QueueItemIDs {
		item := surface.QueueItems[id]
		if item == nil {
			continue
		}
		if a.knownFeishuRecall(bot, item.SourceMessageID) {
			recalled[id] = true
		}
		for _, source := range item.SourceMessageIDs {
			if source != item.SourceMessageID && a.knownFeishuRecall(bot, source) {
				recalled[id] = true
			}
		}
	}
	allow, events := a.service.FilterUnsentInput(e, recalled)
	if len(recalled) > 0 {
		log.Printf("feishu withdrawn inputs skipped: gateway=%s count=%d", bot, len(recalled))
	}
	if len(events) > 0 {
		a.handleUIEventsLocked(context.Background(), events)
	}
	return allow
}

func (a *App) stopRecalledDeliveryLocked(record finalDeliveryRecord) error {
	record.Stopped = "reply_target_recalled"
	a.clearFinalDeliveryFailureNoticeLocked(record)
	if err := a.saveFinalDeliveryLocked(record); err != nil {
		a.finalDeliveries.records[record.ID] = record
		return err
	}
	log.Printf("final delivery stopped: gateway=%s delivery=%s reason=%s", record.GatewayID, record.ID, record.Stopped)
	return nil
}
