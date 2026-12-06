package daemon

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
)

type shutdownNoticeDelivery struct {
	eventcontract.Event
	operations []feishu.Operation
}

// Called under a.mu, together with target eligibility. Freeze routing and card
// projection before any drain/cleanup; workers never read or mutate service state.
func (a *App) prepareShutdownNoticeLocked(event eventcontract.Event) (shutdownNoticeDelivery, bool) {
	chatID := a.service.SurfaceChatID(event.SurfaceSessionID)
	actorID := a.service.SurfaceActorUserID(event.SurfaceSessionID)
	gatewayID := strings.TrimSpace(a.service.SurfaceGatewayID(event.SurfaceSessionID))
	if gatewayID == "" {
		// Match MultiGatewayController's sole-bot fallback before grouping, so a
		// legacy empty ID and an explicit ID cannot race on the same bot runtime.
		if statuses := gatewayStatuses(a.gateway); len(statuses) == 1 {
			gatewayID = strings.TrimSpace(statuses[0].GatewayID)
		}
	}
	receiveID, receiveType := feishu.ResolveReceiveTarget(chatID, actorID)
	if receiveID == "" || receiveType == "" {
		log.Printf("daemon shutdown: final notice skipped: surface=%s reason=missing_recipient", event.SurfaceSessionID)
		return shutdownNoticeDelivery{}, false
	}
	event.GatewayID = gatewayID
	event.DaemonLifecycleID = a.daemonLifecycleID
	event.Payload = nil
	operations := a.projector.ProjectEvent(chatID, event.Normalized())
	for i := range operations {
		operations[i].GatewayID = gatewayID
		operations[i].SurfaceSessionID = event.SurfaceSessionID
		operations[i].ReceiveID = receiveID
		operations[i].ReceiveIDType = receiveType
	}
	return shutdownNoticeDelivery{event, operations}, true
}

func (a *App) startShutdownNotices(deliveries []shutdownNoticeDelivery) <-chan struct{} {
	done := make(chan struct{})
	if len(deliveries) == 0 {
		close(done)
		return done
	}
	groups := make(map[string][]shutdownNoticeDelivery)
	for _, delivery := range deliveries {
		groups[delivery.GatewayID] = append(groups[delivery.GatewayID], delivery)
	}
	var workers sync.WaitGroup
	for gatewayID, deliveries := range groups {
		workers.Add(1)
		go func(gatewayID string, deliveries []shutdownNoticeDelivery) {
			defer workers.Done()
			// Preserve per-bot ordering while isolating slow bots from each other.
			for _, delivery := range deliveries {
				deadline := time.Now().Add(a.shutdownNoticeTimeoutValue())
				a.shutdownMu.Lock()
				if !a.shutdownDeadline.IsZero() && a.shutdownDeadline.Before(deadline) {
					deadline = a.shutdownDeadline
				}
				a.shutdownMu.Unlock()
				if !time.Now().Before(deadline) {
					log.Printf("daemon shutdown: final notice skipped: gateway=%s surface=%s reason=deadline", gatewayID, delivery.SurfaceSessionID)
					continue
				}
				ctx, cancel := context.WithDeadline(context.Background(), deadline)
				log.Printf("daemon shutdown: final notice sending: gateway=%s surface=%s", gatewayID, delivery.SurfaceSessionID)
				err := a.gateway.Apply(ctx, delivery.operations)
				cancel()
				if err != nil {
					log.Printf("daemon shutdown: final notice failed: gateway=%s surface=%s err=%v", gatewayID, delivery.SurfaceSessionID, err)
				} else {
					log.Printf("daemon shutdown: final notice delivered: gateway=%s surface=%s", gatewayID, delivery.SurfaceSessionID)
				}
			}
		}(gatewayID, deliveries)
	}
	go func() {
		workers.Wait()
		close(done)
	}()
	return done
}

func (a *App) waitShutdownNotices(done <-chan struct{}) {
	timer := time.NewTimer(a.shutdownTimeRemaining(a.shutdownGracePeriodValue()))
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("daemon shutdown: final notice fanout reached shutdown deadline")
	}
}
