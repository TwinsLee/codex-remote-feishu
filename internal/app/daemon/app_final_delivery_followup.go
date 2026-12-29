package daemon

import (
	"fmt"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	previewpkg "github.com/kxn/codex-remote-feishu/internal/adapter/feishu/preview"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

// Only the first live delivery calls this. Never persist or replay the command.
func (a *App) markDeliveredTurnReadLocked(r finalDeliveryRecord) {
	b := r.Block
	if a.shuttingDown || !r.complete() || r.Stopped != "" || r.LifecycleID != a.daemonLifecycleID ||
		r.Route.ActorID == "" || r.SurfaceID != "feishu:"+r.GatewayID+":user:"+r.Route.ActorID ||
		r.Route.ThreadID != b.ThreadID || b.ThreadID == "" || b.TurnID == "" || r.SourceMessageID == "" {
		return
	}
	if wait, reason := a.finalDeliveryEligibilityLocked(r); wait || reason != "" || a.knownFeishuRecall(r.GatewayID, r.SourceMessageID) {
		return
	}
	// A follow-up may be queued, dispatching, or running. Only Codex can
	// atomically check that this answer's read revision still applies.
	surface := a.service.Surface(r.SurfaceID)
	inst := a.service.Instance(b.InstanceID)
	if surface.AttachedInstanceID != b.InstanceID || surface.ProductMode != state.ProductModeNormal ||
		surface.PendingHeadless != nil ||
		inst == nil || !inst.Online || !inst.Managed || inst.Source != "headless" || inst.Backend != agentproto.BackendCodex {
		return
	}
	cmd := agentproto.Command{Kind: agentproto.CommandThreadFinalDelivered, CommandID: a.nextCommandID(),
		Origin: agentproto.Origin{Surface: r.SurfaceID}, Target: agentproto.Target{ThreadID: b.ThreadID, TurnID: b.TurnID}}
	a.mu.Unlock()
	err := a.sendAgentCommand(b.InstanceID, cmd)
	a.mu.Lock()
	a.debugf("final delivery read notification: delivery=%s sent=%t", r.ID, err == nil)
}

type finalDeliveryPreviewFollowup struct {
	event      eventcontract.Event
	operations []feishu.Operation
	request    previewpkg.FinalBlockPreviewRequest
	err        error
}

func finalDeliveryFailureNoticeKey(event eventcontract.Event) string {
	if event.Block == nil {
		return ""
	}
	return "final_delivery:" + finalDeliveryDigest([]any{event.SurfaceSessionID, event.Block.ThreadID, event.Block.TurnID, event.Block.ItemID, event.Block.ID, event.SourceMessageID, event.Block.Text})
}

func (a *App) clearFinalDeliveryFailureNoticeLocked(record finalDeliveryRecord) {
	pending := a.pendingGlobalRuntimeNotices[record.SurfaceID]
	kept := pending[:0]
	removedHead := false
	for index, event := range pending {
		if event.Notice != nil && event.Notice.DeliveryFamily == control.NoticeDeliveryFamilyGatewayApplyFailure && event.Notice.DeliveryDedupKey == record.FailureNoticeKey {
			if index == 0 {
				removedHead = true
			}
			continue
		}
		kept = append(kept, event)
	}
	if removedHead {
		// A notice may be sending with a.mu released. Its old queue cursor must
		// not pop the new head after this selective removal.
		if flush := a.runtimeNoticeFlushes[record.SurfaceID]; flush != nil {
			flush.retired = true
			delete(a.runtimeNoticeFlushes, record.SurfaceID)
		}
	}
	if len(kept) == 0 {
		delete(a.pendingGlobalRuntimeNotices, record.SurfaceID)
	} else {
		a.pendingGlobalRuntimeNotices[record.SurfaceID] = kept
	}
}

// Preserve the existing best-effort preview repair, but only after the primary
// message has a durable ACK and still belongs to this lifecycle and route.
func (a *App) scheduleFinalDeliveryPreviewPatchLocked(id, messageID string) {
	followup, ok := a.finalDeliveries.previews[id]
	if !ok {
		return
	}
	delete(a.finalDeliveries.previews, id)
	record := a.finalDeliveries.records[id]
	for i := range followup.operations {
		if followup.operations[i].Kind == feishu.OperationSendCard {
			followup.operations[i].MessageID = messageID
			break
		}
	}
	a.maybeScheduleSecondChanceFinalPatchLocked(record.GatewayID, record.Route.ChatID, followup.event, followup.operations, followup.request, followup.err)
}

// A removed app can later be bootstrapped with the same AppID/generation.
// Cancellation is therefore part of durable identity retirement, not a tick
// heuristic. Failure must stop the identity transaction before it can commit.
func (a *App) retireFinalDeliveriesLocked(gatewayID string) error {
	if a.headlessRuntime.Paths.StateDir == "" {
		return nil
	}
	if err := a.loadFinalDeliveriesLocked(); err != nil {
		return err
	}
	for _, record := range a.finalDeliveries.records {
		if record.GatewayID != gatewayID || record.complete() {
			continue
		}
		if cancel := a.finalDeliveries.inflight[record.ID]; cancel != nil {
			cancel()
		}
		delete(a.finalDeliveries.previews, record.ID)
		record.Stopped = "bot_identity_retired"
		if err := a.saveFinalDeliveryLocked(record); err != nil {
			a.finalDeliveries.records[record.ID] = record
			return fmt.Errorf("retire final output for gateway %s: %w", gatewayID, err)
		}
	}
	return nil
}
