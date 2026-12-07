package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	gatewaypkg "github.com/kxn/codex-remote-feishu/internal/adapter/feishu/gateway"
	"github.com/kxn/codex-remote-feishu/internal/xutil"
)

// FrozenMessage is the exact rendered payload reused by every delivery attempt.
type FrozenMessage struct {
	MsgType string `json:"msgType"`
	Content string `json:"content"`
}

type MessageDeliveryIdentity struct {
	AppID      string
	Generation uint64
}

type MessageDeliveryIdentityProvider interface {
	MessageDeliveryIdentity(gatewayID string) (MessageDeliveryIdentity, error)
}

func (c *MultiGatewayController) MessageDeliveryIdentity(gatewayID string) (MessageDeliveryIdentity, error) {
	gatewayID = gatewaypkg.NormalizeGatewayID(gatewayID)
	c.mu.RLock()
	defer c.mu.RUnlock()
	worker := c.workers[gatewayID]
	if gatewayID == "" || worker == nil || !worker.config.Enabled || worker.runtime == nil || strings.TrimSpace(worker.config.AppID) == "" {
		return MessageDeliveryIdentity{}, fmt.Errorf("message delivery identity unavailable: gateway %s", gatewayID)
	}
	return MessageDeliveryIdentity{AppID: strings.TrimSpace(worker.config.AppID), Generation: worker.generation}, nil
}

func (g *LiveGateway) MessageDeliveryIdentity(gatewayID string) (MessageDeliveryIdentity, error) {
	if g == nil || gatewaypkg.NormalizeGatewayID(gatewayID) != g.config.GatewayID || strings.TrimSpace(gatewayID) == "" || strings.TrimSpace(g.config.AppID) == "" {
		return MessageDeliveryIdentity{}, fmt.Errorf("message delivery identity unavailable: gateway %s", gatewayID)
	}
	return MessageDeliveryIdentity{AppID: strings.TrimSpace(g.config.AppID)}, nil
}

func FreezeMessageOperation(operation Operation) (FrozenMessage, error) {
	switch operation.Kind {
	case OperationSendText:
		msgType, content, err := sendTextPayload(operation)
		return FrozenMessage{MsgType: msgType, Content: content}, err
	case OperationSendCard:
		content, err := json.Marshal(trimCardPayloadForMessageTransport(renderOperationCard(operation, operation.effectiveCardEnvelope())))
		return FrozenMessage{MsgType: "interactive", Content: string(content)}, err
	default:
		return FrozenMessage{}, fmt.Errorf("freeze message failed: unsupported operation %s", operation.Kind)
	}
}

type messageDeliveryUUIDContextKey struct{}

func messageDeliveryUUID(ctx context.Context) string {
	uuid, _ := ctx.Value(messageDeliveryUUIDContextKey{}).(string)
	return uuid
}

func validateMessageDeliveryIdentity(operation Operation, identity MessageDeliveryIdentity, checkGeneration bool) error {
	if strings.TrimSpace(operation.GatewayID) == "" || strings.TrimSpace(operation.ExpectedAppID) == "" {
		return fmt.Errorf("reliable message delivery requires explicit gateway and expected app id")
	}
	if strings.TrimSpace(operation.ExpectedAppID) != strings.TrimSpace(identity.AppID) || (checkGeneration && operation.ExpectedGeneration != identity.Generation) {
		return fmt.Errorf("message delivery identity mismatch: expected app=%s generation=%d, resolved app=%s generation=%d", operation.ExpectedAppID, operation.ExpectedGeneration, identity.AppID, identity.Generation)
	}
	return nil
}

func (g *LiveGateway) applyReliableMessage(ctx context.Context, operation *Operation) error {
	identity, err := g.MessageDeliveryIdentity(operation.GatewayID)
	if err != nil {
		return err
	}
	// The controller fences its generation against the same locked runtime
	// snapshot used for dispatch. A direct LiveGateway has generation zero.
	if err := validateMessageDeliveryIdentity(*operation, identity, false); err != nil {
		return err
	}
	if strings.TrimSpace(operation.DeliveryUUID) == "" || operation.FrozenMessage == nil {
		return fmt.Errorf("reliable message delivery requires UUID and frozen payload")
	}
	frozen := *operation.FrozenMessage
	switch operation.Kind {
	case OperationSendText:
		if frozen.MsgType != "text" && frozen.MsgType != "post" {
			return fmt.Errorf("reliable text delivery has invalid frozen message type %q", frozen.MsgType)
		}
	case OperationSendCard:
		if frozen.MsgType != "interactive" {
			return fmt.Errorf("reliable card delivery has invalid frozen message type %q", frozen.MsgType)
		}
	default:
		return fmt.Errorf("reliable message delivery does not support operation %s", operation.Kind)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(frozen.Content), &payload); err != nil || payload == nil {
		return fmt.Errorf("reliable message delivery requires a frozen JSON object")
	}
	ctx = context.WithValue(ctx, messageDeliveryUUIDContextKey{}, operation.DeliveryUUID)
	messageID := ""
	if replyTo := strings.TrimSpace(operation.ReplyToMessageID); replyTo != "" {
		resp, err := g.replyMessageFn(ctx, replyTo, frozen.MsgType, frozen.Content)
		if err != nil {
			return err
		}
		if resp == nil {
			return fmt.Errorf("reliable message reply failed: missing response")
		}
		if !resp.Success() {
			return newAPIError("im.v1.message.reply", resp.ApiResp, resp.CodeError)
		}
		if resp.Data != nil {
			messageID = strings.TrimSpace(xutil.StringValue(resp.Data.MessageId))
		}
	} else {
		receiveID, receiveIDType := operation.ReceiveID, operation.ReceiveIDType
		if receiveID == "" || receiveIDType == "" {
			receiveID, receiveIDType = gatewaypkg.ResolveReceiveTarget(operation.ChatID, "")
		}
		if receiveID == "" || receiveIDType == "" {
			return fmt.Errorf("reliable message create failed: missing receive target")
		}
		resp, err := g.createMessageFn(ctx, receiveIDType, receiveID, frozen.MsgType, frozen.Content)
		if err != nil {
			return err
		}
		if resp == nil {
			return fmt.Errorf("reliable message create failed: missing response")
		}
		if !resp.Success() {
			return newAPIError("im.v1.message.create", resp.ApiResp, resp.CodeError)
		}
		if resp.Data != nil {
			messageID = strings.TrimSpace(xutil.StringValue(resp.Data.MessageId))
		}
	}
	if messageID == "" {
		return fmt.Errorf("reliable message delivery failed: missing message id in successful response")
	}
	operation.MessageID = messageID
	g.recordSurfaceMessage(messageID, operation.SurfaceSessionID)
	return nil
}
