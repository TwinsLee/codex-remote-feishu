package feishu

import (
	"context"
	"log"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

const gatewayWSDispatchLimit = 64

type gatewayWSQueuedFrame struct {
	conn  *websocket.Conn
	frame larkws.Frame
	done  <-chan struct{}
}

// One serial dispatcher survives transport reconnects. Protocol reads and pongs
// remain independent of synchronous card callbacks without reordering actions.
func (r *gatewayWSRunner) dispatchFrames(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case work := <-r.dispatchQueue:
			select {
			case <-ctx.Done():
				return
			case <-work.done:
				log.Printf("feishu ws dispatch skipped: gateway=%s frame=%s reason=session_closed", r.config.GatewayID, larkws.Headers(work.frame.Headers).GetString(larkws.HeaderMessageID))
				continue
			default:
			}
			if err := r.handleDataFrame(ctx, work.conn, work.frame); err != nil {
				_ = work.conn.Close()
			}
		}
	}
}

func (r *gatewayWSRunner) logFrameReceipt(frame larkws.Frame) {
	headers := larkws.Headers(frame.Headers)
	if larkws.MessageType(headers.GetString(larkws.HeaderType)) != larkws.MessageTypeEvent {
		return
	}
	eventID, messageID := gatewayWSEventIDs(frame.Payload)
	log.Printf("feishu ws received: gateway=%s event=%s message=%s frame=%s trace=%s seq=%d sum=%d", r.config.GatewayID, eventID, messageID, headers.GetString(larkws.HeaderMessageID), headers.GetString(larkws.HeaderTraceID), headers.GetInt(larkws.HeaderSeq), headers.GetInt(larkws.HeaderSum))
}
