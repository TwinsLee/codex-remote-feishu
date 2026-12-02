package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

const gatewaySyncCardTestPayload = `{"schema":"2.0","header":{"event_id":"sync-card","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou_user"},"action":{"tag":"button","value":{}},"context":{"open_message_id":"om_card","open_chat_id":"oc_chat"}}}`

func TestGatewayWSSynchronousCallbackDoesNotBlockHealthOrRecovery(t *testing.T) {
	t.Parallel()
	card := []byte(gatewaySyncCardTestPayload)
	message := messageEventPayload(t, "after reconnect")
	var respond atomic.Bool
	respond.Store(true)
	firstClosed := make(chan struct{}, 1)
	reconnected := make(chan struct{}, 1)
	server, _ := newGatewayHealthServer(t, func(conn *websocket.Conn, attempt int) {
		if attempt == 1 {
			defer func() { firstClosed <- struct{}{} }()
			if writeGatewayHealthEvent(conn, "sync", card) != nil {
				return
			}
		} else {
			if writeGatewayHealthEvent(conn, "next", message) != nil {
				return
			}
			select {
			case reconnected <- struct{}{}:
			default:
			}
		}
		for {
			frame, err := readGatewayHealthFrame(conn)
			if err != nil {
				return
			}
			if larkws.Headers(frame.Headers).GetString(larkws.HeaderType) == string(larkws.MessageTypePing) && (attempt > 1 || respond.Load()) {
				if writeGatewayHealthPong(conn) != nil {
					return
				}
			}
		}
	})
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
		cancel()
	}()
	started := make(chan struct{}, 1)
	continued := make(chan struct{}, 1)
	events := dispatcher.NewEventDispatcher("", "")
	events.OnP2CardActionTrigger(func(ctx context.Context, _ *larkcallback.CardActionTriggerEvent) (*larkcallback.CardActionTriggerResponse, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return &larkcallback.CardActionTriggerResponse{}, nil
	})
	events.OnP2MessageReceiveV1(func(context.Context, *larkim.P2MessageReceiveV1) error {
		continued <- struct{}{}
		return nil
	})
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "sync-health", AppID: "test", AppSecret: "test", Domain: server.URL}, events, nil)
	ended := make(chan error, 1)
	go func() { ended <- runner.Run(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("synchronous card callback did not start")
	}
	select {
	case <-firstClosed:
		t.Fatal("blocked business callback caused a healthy transport to close")
	case <-time.After(12 * time.Second):
	}
	respond.Store(false)
	select {
	case <-reconnected:
	case <-time.After(15 * time.Second):
		t.Fatal("lost transport could not reconnect while the callback was blocked")
	}
	select {
	case <-continued:
		t.Fatal("later business event overtook the synchronous callback")
	default:
	}
	close(release)
	released = true
	select {
	case <-continued:
	case <-time.After(3 * time.Second):
		t.Fatal("serial event processing did not resume after callback completion")
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not stop")
	}
}

func TestGatewayWSAuthFailureCancelsOwnedDispatcher(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	stopped := make(chan struct{})
	events := dispatcher.NewEventDispatcher("", "")
	events.OnP2CardActionTrigger(func(ctx context.Context, _ *larkcallback.CardActionTriggerEvent) (*larkcallback.CardActionTriggerResponse, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return &larkcallback.CardActionTriggerResponse{}, nil
	})
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	var endpoints atomic.Int32
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?service_id=1"
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, _ *http.Request) {
		if endpoints.Add(1) > 1 {
			_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Code: larkws.AuthFailed})
			return
		}
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Code: larkws.OK, Data: &larkws.Endpoint{Url: wsURL, ClientConfig: &larkws.ClientConfig{PingInterval: 1, ReconnectInterval: 1, ReconnectNonce: 1}}})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, req *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if writeGatewayHealthEvent(conn, "auth-stops", []byte(gatewaySyncCardTestPayload)) == nil {
			<-started
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "auth-stops", Domain: server.URL}, events, nil)
	ended := make(chan error, 1)
	go func() { ended <- runner.Run(ctx) }()
	select {
	case err := <-ended:
		if !isGatewayAuthError(err) {
			t.Fatalf("expected terminal authentication error, got %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("gateway did not reach terminal authentication failure")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Run returned but left its dispatcher callback alive")
	}
}
