package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	previewpkg "github.com/kxn/codex-remote-feishu/internal/adapter/feishu/preview"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func (a *App) reliableFinalDeliveryEnabled(event eventcontract.Event) bool {
	return strings.TrimSpace(a.headlessRuntime.Paths.StateDir) != "" && event.Kind == eventcontract.KindBlockCommitted && event.Block != nil && event.Block.Final && event.Command == nil && event.DaemonCommand == nil
}

func currentFinalDeliveryRoute(surface *state.SurfaceConsoleRecord) finalDeliveryRoute {
	if surface == nil {
		return finalDeliveryRoute{}
	}
	return finalDeliveryRoute{ThreadID: surface.SelectedThreadID, Workspace: surface.ClaimedWorkspaceKey, Backend: string(surface.Backend), ProductMode: string(surface.ProductMode), ProfileID: strings.Join([]string{surface.CodexProfileID, surface.ClaudeProfileID, surface.OpenCodeProfileID}, "/"), RouteMode: string(surface.RouteMode), ChatID: surface.ChatID, ActorID: surface.ActorUserID}
}

func (a *App) finalDeliveryIdentityLocked(gatewayID string) (string, uint64, error) {
	if a.feishuBotIdentityState.store != nil {
		identity, ok := a.feishuBotIdentityState.store.Get(gatewayID)
		if !ok || identity.Pending != nil {
			return "", 0, fmt.Errorf("final delivery bot identity is unavailable")
		}
		return identity.AppID, identity.Generation, nil
	}
	if provider, ok := a.gateway.(feishu.MessageDeliveryIdentityProvider); ok {
		identity, err := provider.MessageDeliveryIdentity(gatewayID)
		return identity.AppID, 0, err
	}
	return "", 0, fmt.Errorf("final delivery requires a bot identity")
}

func finalDeliveryDigest(value any) string {
	raw, _ := json.Marshal(value)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (a *App) projectFinalDeliveryLocked(event eventcontract.Event, record finalDeliveryRecord) ([]feishu.Operation, error) {
	event.DaemonLifecycleID = record.LifecycleID
	event.Payload = nil
	ops := a.decorateReviewOperationsLocked(event, a.projector.ProjectEvent(record.Route.ChatID, event.Normalized()))
	for i := range ops {
		ops[i].GatewayID = record.GatewayID
		ops[i].SurfaceSessionID = record.SurfaceID
		ops[i].ReceiveID = record.ReceiveID
		ops[i].ReceiveIDType = record.ReceiveIDType
		ops[i].ExpectedAppID = record.AppID
	}
	return ops, nil
}

func freezeFinalDeliveryParts(record finalDeliveryRecord, operations []feishu.Operation) ([]finalDeliveryPart, error) {
	if len(operations) == 0 {
		return nil, fmt.Errorf("final delivery produced no messages")
	}
	parts := make([]finalDeliveryPart, len(operations))
	for i, operation := range operations {
		message, err := feishu.FreezeMessageOperation(operation)
		if err != nil {
			return nil, err
		}
		// Fixed at receipt creation; lifecycle/retry counts are never in the key.
		parts[i] = finalDeliveryPart{UUID: finalDeliveryDigest([]any{record.ID, i})[:40], Message: message}
	}
	return parts, nil
}

func (a *App) newFinalDeliveryLocked(event eventcontract.Event) (finalDeliveryRecord, error) {
	surface := a.service.Surface(event.SurfaceSessionID)
	if surface == nil {
		return finalDeliveryRecord{}, fmt.Errorf("final delivery surface is unavailable")
	}
	appID, generation, err := a.finalDeliveryIdentityLocked(event.GatewayID)
	if err != nil {
		return finalDeliveryRecord{}, err
	}
	route := currentFinalDeliveryRoute(surface)
	receiveID, receiveType := feishu.ResolveReceiveTarget(route.ChatID, route.ActorID)
	if receiveID == "" || receiveType == "" {
		return finalDeliveryRecord{}, fmt.Errorf("final delivery receive target is unavailable")
	}
	now := time.Now()
	record := finalDeliveryRecord{GatewayID: event.GatewayID, AppID: appID, IdentityGeneration: generation, SurfaceID: event.SurfaceSessionID, ReceiveID: receiveID, ReceiveIDType: receiveType, ReplyToMessageID: event.SourceMessageID, LifecycleID: a.daemonLifecycleID, Route: route, Block: *event.Block, CreatedAt: now.UTC(), ExpiresAt: now.Add(finalDeliveryRetryWindow).UTC()}
	// Output identity is independent of the selected parent route (review mode).
	record.ID = finalDeliveryDigest([]any{record.GatewayID, record.AppID, generation, record.SurfaceID, event.Block.ThreadID, event.Block.TurnID, event.Block.ItemID, event.Block.ID, event.SourceMessageID, event.Block.Text})
	record.SourceMessageID = event.SourceMessageID
	record.FailureNoticeKey = finalDeliveryFailureNoticeKey(event)
	record.Block.Text = "" // The frozen wire payload is the sole retained body.
	ops, err := a.projectFinalDeliveryLocked(event, record)
	if err != nil {
		return record, err
	}
	if len(ops) > 0 {
		record.ReplyToMessageID = ops[0].ReplyToMessageID
	}
	record.Parts, err = freezeFinalDeliveryParts(record, ops)
	return record, err
}

// The plain final is durable before optional network preview work starts. A
// crash during preview can therefore deliver the original, still complete answer.
func (a *App) deliverFinalUIEventLocked(ctx context.Context, event eventcontract.Event) error {
	if err := a.loadFinalDeliveriesLocked(); err != nil {
		return err
	}
	event.GatewayID = strings.TrimSpace(event.GatewayID)
	if event.GatewayID == "" {
		event.GatewayID = a.service.SurfaceGatewayID(event.SurfaceSessionID)
	}
	record, err := a.newFinalDeliveryLocked(event)
	if err != nil {
		return err
	}
	if existing, ok := a.finalDeliveries.records[record.ID]; ok {
		if existing.complete() || existing.Stopped != "" {
			return nil
		}
		if a.finalDeliveries.inflight[record.ID] != nil {
			return nil
		}
		return a.sendFinalDeliveryLocked(ctx, existing.ID)
	}
	if err := a.saveFinalDeliveryLocked(record); err != nil {
		return err
	}
	a.finalDeliveries.deadlines[record.ID] = time.Now().Add(finalDeliveryRetryWindow)
	previewCtx, cancel := a.newTimeoutContext(ctx, a.finalPreviewTimeout)
	a.finalDeliveries.inflight[record.ID] = cancel
	if a.finalBlockPreviewer != nil {
		req := previewpkg.FinalBlockPreviewRequest{GatewayID: record.GatewayID, SurfaceSessionID: record.SurfaceID, ChatID: record.Route.ChatID, ActorUserID: record.Route.ActorID, WorkspaceRoot: a.previewWorkspaceRoot(record.SurfaceID, *event.Block), ThreadCWD: a.previewThreadCWD(record.SurfaceID, *event.Block), PreviewGrantKey: a.previewGrantKey(record.GatewayID, record.SurfaceID, *event.Block), TurnDiffSnapshot: event.TurnDiffSnapshot, Block: *event.Block}
		a.mu.Unlock()
		result, previewErr := a.finalBlockPreviewer.RewriteFinalBlock(previewCtx, req)
		a.mu.Lock()
		if previewErr != nil {
			log.Printf("final delivery preview failed: surface=%s err=%v", record.SurfaceID, previewErr)
		}
		if result.Block.Final && result.Block.Text != "" {
			event.Block = &result.Block
			event.TurnDiffPreview = result.TurnDiffPreview
			if ops, projectErr := a.projectFinalDeliveryLocked(event, record); projectErr == nil {
				if parts, freezeErr := freezeFinalDeliveryParts(record, ops); freezeErr == nil {
					current := a.finalDeliveries.records[record.ID]
					current.Parts = parts
					if err := a.saveFinalDeliveryLocked(current); err != nil {
						cancel()
						delete(a.finalDeliveries.inflight, record.ID)
						return err
					}
				}
			}
		}
		if previewErr != nil {
			event.DaemonLifecycleID = record.LifecycleID
			ops, _ := a.projectFinalDeliveryLocked(event, record)
			a.finalDeliveries.previews[record.ID] = finalDeliveryPreviewFollowup{event: event, operations: ops, request: req, err: previewErr}
		}
	}
	cancel()
	delete(a.finalDeliveries.inflight, record.ID)
	err = a.sendFinalDeliveryLocked(ctx, record.ID)
	if err == nil {
		a.traceAssistantBlock(event)
		if event.MarkReadOnDelivery {
			a.markDeliveredTurnReadLocked(a.finalDeliveries.records[record.ID])
		}
	}
	return err
}
