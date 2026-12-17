package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
)

func TestGatewayWSRejoinsAfterLostHeartbeatWithoutResettingInboundLane(t *testing.T) {
	t.Parallel()
	first := messageEventPayload(t, "first message")
	second := bytes.ReplaceAll(first, []byte("evt-msg-1"), []byte("evt-msg-2"))
	second = bytes.ReplaceAll(second, []byte("om-msg-1"), []byte("om-msg-2"))
	connectedAgain := make(chan struct{}, 1)
	acks := make(chan string, 8)
	server, _ := newGatewayHealthServer(t, func(conn *websocket.Conn, attempt int) {
		if err := writeGatewayHealthEvent(conn, "first", first); err != nil {
			return
		}
		if attempt > 1 {
			if err := writeGatewayHealthEvent(conn, "second", second); err != nil {
				return
			}
			select {
			case connectedAgain <- struct{}{}:
			default:
			}
		}
		for {
			frame, err := readGatewayHealthFrame(conn)
			if err != nil {
				return
			}
			if larkws.Headers(frame.Headers).GetString(larkws.HeaderType) == string(larkws.MessageTypePing) {
				// The first connection accepts writes but never sends a heartbeat response.
				if attempt > 1 && writeGatewayHealthPong(conn) != nil {
					return
				}
				continue
			}
			var response larkws.Response
			if json.Unmarshal(frame.Payload, &response) != nil || response.StatusCode != http.StatusOK {
				return
			}
			acks <- larkws.Headers(frame.Headers).GetString(larkws.HeaderMessageID)
		}
	})
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	handled := make(chan string, 8)
	states := make(chan GatewayState, 16)
	gateway := NewLiveGateway(LiveGatewayConfig{GatewayID: "health", AppID: "test", AppSecret: "test", BotOpenID: "ou_bot", Domain: server.URL})
	gateway.SetStateHook(func(state GatewayState, _ error) { states <- state })
	ended := make(chan error, 1)
	go func() {
		ended <- gateway.Start(ctx, func(ctx context.Context, action control.Action) *ActionResult {
			handled <- action.MessageID
			if action.MessageID == "om-msg-1" {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return nil
		})
	}()
	select {
	case id := <-handled:
		if id != "om-msg-1" {
			t.Fatalf("first dispatch = %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first message did not reach the real inbound lane")
	}
	select {
	case <-acks:
	case <-time.After(2 * time.Second):
		t.Fatal("business work blocked the first message ACK")
	}
	select {
	case <-connectedAgain:
	case <-time.After(15 * time.Second):
		t.Fatal("silent connection remained connected instead of rejoining")
	}
	select {
	case id := <-handled:
		t.Fatalf("reconnection reset lane ordering or duplicate protection: %q", id)
	default:
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case id := <-handled:
		if id != "om-msg-2" {
			t.Fatalf("replayed message executed again: %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new message did not continue after the original work finished")
	}
	sawDegraded := false
	for len(states) > 0 {
		sawDegraded = <-states == GatewayStateDegraded || sawDegraded
	}
	if !sawDegraded {
		t.Fatal("lost heartbeat was never exposed as degraded")
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not stop after cancellation")
	}
}

func TestGatewayWSHealthyPongsExtendSessionDeadline(t *testing.T) {
	t.Parallel()
	server, wsURL := newGatewayHealthServer(t, func(conn *websocket.Conn, _ int) {
		for {
			if _, err := readGatewayHealthFrame(conn); err != nil {
				return
			}
			if writeGatewayHealthPong(conn) != nil {
				return
			}
		}
	})
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "healthy"}, nil, nil)
	runner.setClientConfig(larkws.ClientConfig{PingInterval: 1})
	ended := make(chan error, 1)
	go func() {
		_, err := runner.runSession(ctx, wsURL)
		ended <- err
	}()
	select {
	case err := <-ended:
		t.Fatalf("healthy connection expired despite regular pongs: %v", err)
	case <-time.After(12 * time.Second):
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("healthy session did not stop after cancellation")
	}
}

func TestGatewayWSBlockedWriteHasDeadline(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server, wsURL := newGatewayHealthServer(t, func(_ *websocket.Conn, _ int) { <-release })
	defer server.Close()
	defer close(release)
	dialer := *websocket.DefaultDialer
	dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil {
			err = conn.(*net.TCPConn).SetWriteBuffer(1024)
		}
		return conn, err
	}
	conn, _, err := dialer.DialContext(t.Context(), wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	runner := newGatewayWSRunner(LiveGatewayConfig{}, nil, nil)
	ended := make(chan error, 1)
	go func() { ended <- runner.writeMessage(conn, websocket.BinaryMessage, make([]byte, 8<<20)) }()
	select {
	case err := <-ended:
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("blocked write did not return a timeout: %v", err)
		}
	case <-time.After(13 * time.Second):
		t.Fatal("blocked transport write remained unbounded")
	}
}

func TestGatewayWSUsesUpdatedPingIntervalFromFirstPong(t *testing.T) {
	t.Parallel()
	for _, eventFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("event_first_%t", eventFirst), func(t *testing.T) {
			t.Parallel()
			testGatewayUpdatedPingInterval(t, eventFirst)
		})
	}
}

func testGatewayUpdatedPingInterval(t *testing.T, eventFirst bool) {
	t.Helper()
	payload := messageEventPayload(t, "before pong")
	pings := make(chan struct{}, 8)
	server, wsURL := newGatewayHealthServer(t, func(conn *websocket.Conn, _ int) {
		for {
			incoming, err := readGatewayHealthFrame(conn)
			if err != nil {
				return
			}
			if larkws.Headers(incoming.Headers).GetString(larkws.HeaderType) != string(larkws.MessageTypePing) {
				continue
			}
			pings <- struct{}{}
			if eventFirst {
				if writeGatewayHealthEvent(conn, "before-pong", payload) != nil {
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			frame := larkws.Frame{Method: int32(larkws.FrameTypeControl), Payload: []byte(`{"PingInterval":1}`), Headers: larkws.Headers{{Key: larkws.HeaderType, Value: string(larkws.MessageTypePong)}}}
			wire, _ := frame.Marshal()
			if conn.WriteMessage(websocket.BinaryMessage, wire) != nil {
				return
			}
		}
	})
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := dispatcher.NewEventDispatcher("", "")
	events.OnP2MessageReceiveV1(func(context.Context, *larkim.P2MessageReceiveV1) error { return nil })
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "dynamic"}, events, nil)
	runner.setClientConfig(larkws.ClientConfig{PingInterval: 60})
	ended := make(chan error, 1)
	go func() {
		_, err := runner.runSession(ctx, wsURL)
		ended <- err
	}()
	for n := 0; n < 2; n++ {
		select {
		case <-pings:
		case <-time.After(3 * time.Second):
			t.Fatal("server's shorter ping interval did not take effect")
		}
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not stop after cancellation")
	}
}

func TestGatewayWSEndpointRequestHasOwnTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "bootstrap", Domain: server.URL}, nil, nil)
	ended := make(chan error, 1)
	go func() { _, _, err := runner.fetchEndpoint(ctx); ended <- err }()
	select {
	case err := <-ended:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("endpoint request did not return a deadline: %v", err)
		}
	case <-time.After(33 * time.Second):
		t.Fatal("endpoint request stayed blocked without a timeout")
	}
}

func newGatewayHealthServer(t *testing.T, handle func(*websocket.Conn, int)) (*httptest.Server, string) {
	t.Helper()
	var attempts atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?service_id=1&device_id=health-test"
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Code: larkws.OK, Data: &larkws.Endpoint{
			Url: wsURL, ClientConfig: &larkws.ClientConfig{PingInterval: 1, ReconnectInterval: 1, ReconnectNonce: 1},
		}})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn, int(attempts.Add(1)))
	})
	return server, wsURL
}

func readGatewayHealthFrame(conn *websocket.Conn) (larkws.Frame, error) {
	_, wire, err := conn.ReadMessage()
	var frame larkws.Frame
	if err == nil {
		err = frame.Unmarshal(wire)
	}
	return frame, err
}

func writeGatewayHealthPong(conn *websocket.Conn) error {
	frame := larkws.Frame{Method: int32(larkws.FrameTypeControl), Service: 1, Headers: larkws.Headers{{Key: larkws.HeaderType, Value: string(larkws.MessageTypePong)}}}
	wire, err := frame.Marshal()
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.BinaryMessage, wire)
}

func writeGatewayHealthEvent(conn *websocket.Conn, id string, payload []byte) error {
	frame := larkws.Frame{Method: int32(larkws.FrameTypeData), Service: 1, Payload: payload, Headers: larkws.Headers{
		{Key: larkws.HeaderType, Value: string(larkws.MessageTypeEvent)},
		{Key: larkws.HeaderMessageID, Value: id}, {Key: larkws.HeaderSum, Value: "1"}, {Key: larkws.HeaderSeq, Value: "0"},
	}}
	wire, err := frame.Marshal()
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	return conn.WriteMessage(websocket.BinaryMessage, wire)
}
