package feishu

import (
	"context"
	"log"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

const gatewayHeartbeatGrace = 10 * time.Second

func (r *gatewayWSRunner) pingLoop(ctx context.Context, done <-chan struct{}, conn *websocket.Conn, serviceID int32, peerFrames <-chan struct{}) {
	// Only this session's connection is closed. ReadMessage then wakes up and
	// Run uses its existing retry policy, preserving the gateway's inbound lane.
	defer conn.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		default:
		}
		// Discard activity from before this ping. Subsequent protocol traffic is
		// evidence of a reachable peer, without waiting for business dispatch.
		select {
		case <-peerFrames:
		default:
		}
		frame := larkws.NewPingFrame(serviceID)
		wire, err := frame.Marshal()
		if err != nil {
			return
		}
		// Match the official SDK's immediate first ping.
		if err := r.writeMessage(conn, websocket.BinaryMessage, wire); err != nil {
			if ctx.Err() == nil {
				log.Printf("feishu ws heartbeat failed: gateway=%s err=%s", r.config.GatewayID, gatewayWSErrorClass(err))
			}
			return
		}
		timer := time.NewTimer(gatewayHeartbeatGrace)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
			log.Printf("feishu ws heartbeat timeout: gateway=%s wait=%s", r.config.GatewayID, gatewayHeartbeatGrace)
			return
		case <-peerFrames:
			timer.Stop()
		}
		// An event may confirm reachability before the pong delivers new config.
		// Reschedule against the same origin on later traffic, never extending the
		// interval merely because business events keep arriving.
		confirmedAt := time.Now()
		for wait := true; wait; {
			timer.Reset(time.Until(confirmedAt.Add(r.currentPingInterval())))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-done:
				timer.Stop()
				return
			case <-peerFrames:
				timer.Stop()
			case <-timer.C:
				wait = false
			}
		}
	}
}
