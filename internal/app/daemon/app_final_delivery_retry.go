package daemon

import (
	"context"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
)

func finalDeliveryBackoff(attempt int) time.Duration {
	if attempt > 6 {
		attempt = 6
	}
	if attempt < 1 {
		attempt = 1
	}
	return time.Second * time.Duration(1<<attempt)
}

// Returns wait=true during legitimate startup recovery of the same durable
// target; it never attaches, changes selection, or sends any agent command.
func (a *App) finalDeliveryEligibilityLocked(record finalDeliveryRecord) (wait bool, reason string) {
	appID, generation, err := a.finalDeliveryIdentityLocked(record.GatewayID)
	if err != nil {
		return true, ""
	}
	if appID != record.AppID || generation != record.IdentityGeneration {
		return false, "bot_identity_changed"
	}
	surface := a.service.Surface(record.SurfaceID)
	if surface == nil {
		return true, ""
	}
	if surface.Abandoning {
		return false, "surface_abandoning"
	}
	if surface.SelectedThreadID == "" && record.Route.ThreadID != "" {
		if a.surfaceResumeRuntime.store != nil {
			entry, ok := a.surfaceResumeRuntime.store.Get(record.SurfaceID)
			if ok && entry.ResumeThreadID == record.Route.ThreadID && entry.GatewayID == record.GatewayID {
				return true, ""
			}
		}
		return false, "surface_detached"
	}
	currentRoute := currentFinalDeliveryRoute(surface)
	// Group actors change on every incoming message; the frozen recipient is
	// still the same chat. Do not let another member's /status cancel a reply.
	if record.ReceiveIDType == "chat_id" {
		currentRoute.ActorID = record.Route.ActorID
	}
	if currentRoute != record.Route {
		return false, "surface_target_changed"
	}
	return false, ""
}

func (a *App) cancelChangedFinalDeliveriesLocked(clearTargets map[string]bool) {
	if !a.finalDeliveries.loaded && a.headlessRuntime.Paths.StateDir != "" {
		if err := a.loadFinalDeliveriesLocked(); err != nil {
			return
		}
	}
	for _, record := range a.finalDeliveries.records {
		if record.complete() || record.Stopped != "" {
			continue
		}
		_, reason := a.finalDeliveryEligibilityLocked(record)
		if clearTargets[record.SurfaceID] {
			reason = "surface_target_cleared"
		}
		if reason == "" {
			continue
		}
		if cancel := a.finalDeliveries.inflight[record.ID]; cancel != nil {
			cancel()
		}
		record.Stopped = reason
		if err := a.saveFinalDeliveryLocked(record); err != nil {
			// Fail closed in this process even if disk cancellation cannot commit.
			a.finalDeliveries.records[record.ID] = record
			log.Printf("final delivery cancellation persist failed: delivery=%s err=%v", record.ID, err)
		}
	}
}

func (a *App) finalDeliveryExpiredLocked(record finalDeliveryRecord, now time.Time) string {
	wall := now.Round(0)
	if wall.Before(record.CreatedAt) || (!record.LastAttemptAt.IsZero() && wall.Before(record.LastAttemptAt)) {
		return "clock_moved_backwards"
	}
	if !wall.Before(record.ExpiresAt) {
		return "retry_window_expired"
	}
	if deadline, ok := a.finalDeliveries.deadlines[record.ID]; ok && !now.Before(deadline) {
		return "retry_window_expired"
	}
	return ""
}

func (a *App) maybeRetryFinalDeliveriesLocked(ctx context.Context, now time.Time) {
	if a.shuttingDown || a.headlessRuntime.Paths.StateDir == "" {
		return
	}
	if a.finalDeliveries.loaded && a.finalDeliveries.loadErr != nil {
		return
	}
	if err := a.loadFinalDeliveriesLocked(); err != nil {
		return
	}
	ids := make([]string, 0, len(a.finalDeliveries.records))
	for id := range a.finalDeliveries.records {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return a.finalDeliveries.records[ids[i]].CreatedAt.Before(a.finalDeliveries.records[ids[j]].CreatedAt)
	})
	for _, id := range ids {
		record := a.finalDeliveries.records[id]
		if record.complete() || record.Stopped != "" || a.finalDeliveries.inflight[id] != nil {
			continue
		}
		wait, reason := a.finalDeliveryEligibilityLocked(record)
		if expired := a.finalDeliveryExpiredLocked(record, now); expired != "" {
			reason = expired
		}
		if reason != "" {
			record.Stopped = reason
			if err := a.saveFinalDeliveryLocked(record); err != nil {
				a.finalDeliveries.records[id] = record
			}
			continue
		}
		if wait || now.Before(record.NextAttemptAt) {
			continue
		}
		// Reserve before dropping the lock: ticks cannot start two workers.
		workerCtx, cancel := context.WithCancel(ctx)
		a.finalDeliveries.inflight[id] = cancel
		go func() {
			a.mu.Lock()
			delete(a.finalDeliveries.inflight, id)
			if !a.shuttingDown {
				if err := a.sendFinalDeliveryLocked(workerCtx, id); err != nil {
					log.Printf("final delivery retry pending: delivery=%s err=%v", id, err)
				}
			}
			a.mu.Unlock()
			cancel()
		}()
	}
}

// Caller holds a.mu. The only unlocked operation is sending one immutable
// message. Every successful part is committed before the next part is sent.
func (a *App) sendFinalDeliveryLocked(ctx context.Context, id string) error {
	if a.shuttingDown {
		return fmt.Errorf("final delivery deferred during shutdown")
	}
	if a.finalDeliveries.inflight[id] != nil {
		return nil
	}
	applyCtx, cancel := a.newTimeoutContext(ctx, a.gatewayApplyTimeout)
	defer cancel()
	a.finalDeliveries.inflight[id] = cancel
	defer delete(a.finalDeliveries.inflight, id)
	for {
		record, ok := a.finalDeliveries.records[id]
		if !ok || record.complete() || record.Stopped != "" {
			return nil
		}
		wait, reason := a.finalDeliveryEligibilityLocked(record)
		if expired := a.finalDeliveryExpiredLocked(record, time.Now()); expired != "" {
			reason = expired
		}
		if reason != "" {
			record.Stopped = reason
			return a.saveFinalDeliveryLocked(record)
		}
		if wait {
			return fmt.Errorf("final delivery awaits original target recovery")
		}
		if record.ReplyToMessageID != "" && a.knownFeishuRecall(record.GatewayID, record.ReplyToMessageID) {
			return a.stopRecalledDeliveryLocked(record)
		}
		now := time.Now().UTC()
		if record.FirstAttemptAt.IsZero() {
			record.FirstAttemptAt = now
		}
		record.LastAttemptAt = now
		record.Attempts++
		record.NextAttemptAt = now.Add(finalDeliveryBackoff(record.Attempts))
		if err := a.saveFinalDeliveryLocked(record); err != nil {
			return err
		}
		provider, ok := a.gateway.(feishu.MessageDeliveryIdentityProvider)
		if !ok {
			return fmt.Errorf("final delivery gateway does not support identity fencing")
		}
		identity, err := provider.MessageDeliveryIdentity(record.GatewayID)
		if err != nil {
			return err
		}
		if identity.AppID != record.AppID {
			return fmt.Errorf("final delivery gateway identity changed")
		}
		index := 0
		for record.Parts[index].MessageID != "" {
			index++
		}
		part := record.Parts[index]
		kind := feishu.OperationSendText
		if part.Message.MsgType == "interactive" {
			kind = feishu.OperationSendCard
		}
		op := feishu.Operation{Kind: kind, GatewayID: record.GatewayID, SurfaceSessionID: record.SurfaceID, ChatID: record.Route.ChatID, ReceiveID: record.ReceiveID, ReceiveIDType: record.ReceiveIDType, ReplyToMessageID: record.ReplyToMessageID, DeliveryUUID: part.UUID, FrozenMessage: &part.Message, ExpectedAppID: record.AppID, ExpectedGeneration: identity.Generation}
		ops := []feishu.Operation{op}
		a.mu.Unlock()
		err = a.gateway.Apply(applyCtx, ops)
		a.mu.Lock()
		if err != nil {
			if record.ReplyToMessageID != "" && feishu.IsRecalledReply(err) {
				if current, ok := a.finalDeliveries.records[id]; ok && current.Stopped == "" && !current.complete() {
					return a.stopRecalledDeliveryLocked(current)
				}
				return nil
			}
			a.observeFeishuPermissionError(record.GatewayID, err)
			return err
		}
		if ops[0].MessageID == "" {
			return fmt.Errorf("final delivery response has no message id")
		}
		current, exists := a.finalDeliveries.records[id]
		if !exists || index >= len(current.Parts) {
			return fmt.Errorf("final delivery receipt disappeared before ACK")
		}
		current.Parts = append([]finalDeliveryPart(nil), current.Parts...)
		current.Parts[index].MessageID = ops[0].MessageID
		if err := a.saveFinalDeliveryLocked(current); err != nil {
			return err
		}
		if current.complete() {
			a.clearFinalDeliveryFailureNoticeLocked(current)
		}
		wait, reason = a.finalDeliveryEligibilityLocked(current)
		if current.Stopped != "" || wait || reason != "" || current.LifecycleID != a.daemonLifecycleID {
			// Preserve the ACK fact without recreating an owner cleared by detach
			// or by bot retirement while the HTTP request was in flight.
			continue
		}
		// This output ACK changes only delivery bookkeeping, never selection.
		if messageKind, ok := outboundSurfaceMessageKind(kind); ok {
			a.service.RecordSurfaceOutboundMessage(record.SurfaceID, ops[0].MessageID, messageKind, record.ReplyToMessageID)
		}
		if index == 0 {
			a.service.RecordFinalCardMessage(record.SurfaceID, record.Block, record.SourceMessageID, ops[0].MessageID, record.LifecycleID)
			a.scheduleFinalDeliveryPreviewPatchLocked(id, ops[0].MessageID)
		}
		log.Printf("final delivery acknowledged: delivery=%s part=%d message=%s", id, index, ops[0].MessageID)
	}
}
