package feishu

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// MessageRecallChecker only returns true on explicit withdrawal evidence.
// A cache-only check never performs network I/O.
type MessageRecallChecker interface {
	MessageRecalled(ctx context.Context, gatewayID, messageID string, verify bool) bool
}

const (
	recallRetention     = 10 * time.Minute
	maxRecentRecalls    = 4096
	RecallLookupTimeout = time.Second
)

func (c *MultiGatewayController) MessageRecalled(ctx context.Context, gatewayID, messageID string, verify bool) bool {
	c.mu.RLock()
	worker := c.workers[gatewayID]
	if worker == nil || !worker.config.Enabled {
		c.mu.RUnlock()
		return false
	}
	runtime, ok := worker.runtime.(MessageRecallChecker)
	generation := worker.generation
	c.mu.RUnlock()
	if !ok || !runtime.MessageRecalled(ctx, gatewayID, messageID, verify) {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.workers[gatewayID] == worker && worker.generation == generation
}

// A recall can arrive before message.receive, when there is no surface to route it to.
func (g *LiveGateway) observeRecall(e *larkim.P2MessageRecalledV1) {
	if e != nil && e.Event != nil && e.Event.MessageId != nil {
		g.rememberRecall(*e.Event.MessageId)
	}
}

func (g *LiveGateway) rememberRecall(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.recalls == nil {
		g.recalls = make(map[string]time.Time)
	}
	var oldest string
	for k, until := range g.recalls {
		if !now.Before(until) {
			delete(g.recalls, k)
			continue
		}
		if oldest == "" || until.Before(g.recalls[oldest]) {
			oldest = k
		}
	}
	if _, ok := g.recalls[id]; !ok && len(g.recalls) >= maxRecentRecalls {
		delete(g.recalls, oldest)
	}
	g.recalls[id] = now.Add(recallRetention)
}

func (g *LiveGateway) knownRecall(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Before(g.recalls[id])
}

func (g *LiveGateway) MessageRecalled(ctx context.Context, gatewayID, id string, verify bool) bool {
	if id == "" || gatewayID == "" || g.config.GatewayID != gatewayID {
		return false
	}
	if g.knownRecall(id) {
		return true
	}
	if !verify || ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, RecallLookupTimeout)
	defer cancel()
	msg, err := g.fetchMessageWithRetry(ctx, id, RetryOff)
	if err == nil && msg != nil && msg.MessageID == id && msg.Deleted {
		g.rememberRecall(id)
		return true
	}
	if err != nil {
		log.Printf("feishu recall check unavailable: gateway=%s message=%s error_type=%T", gatewayID, id, err)
	}
	// The callback may have arrived during an inconclusive or stale read.
	return g.knownRecall(id)
}

// Runs in the existing message worker (or asynchronous command handler),
// never in the WebSocket read loop. Compare with connection time, not text
// similarity or an arbitrary message-age threshold.
func (g *LiveGateway) filterRecalled(handler ActionHandler) ActionHandler {
	if handler == nil {
		return nil
	}
	return func(ctx context.Context, action control.Action) *ActionResult {
		if meta := action.Inbound; meta != nil && action.MessageID != "" && meta.OpenMessageID == action.MessageID {
			g.mu.Lock()
			late := !meta.MessageCreateTime.IsZero() && meta.MessageCreateTime.Before(g.connectedAt)
			g.mu.Unlock()
			if g.MessageRecalled(ctx, action.GatewayID, action.MessageID, late) {
				log.Printf("feishu recalled input skipped: gateway=%s message=%s", action.GatewayID, action.MessageID)
				return nil
			}
		}
		return handler(ctx, action)
	}
}

func recalledReactionTarget(resp *larkim.CreateMessageReactionResp) bool {
	if resp == nil {
		return false
	}
	if resp.Code == 230011 {
		return true
	}
	switch strings.TrimSuffix(strings.ToLower(strings.TrimSpace(resp.Msg)), ".") {
	case "the message was withdrawn", "the message is recalled", "target message has been recalled", "消息已撤回", "目标消息已撤回":
		return true
	}
	return false
}

// Only a reply to a withdrawn anchor is terminal. Other API errors and
// ambiguous transport failures must retain the normal delivery guarantee.
func IsRecalledReply(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api != nil && api.API == "im.v1.message.reply" && api.Code == 230011
}
