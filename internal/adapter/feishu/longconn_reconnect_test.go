package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

func TestGatewayWSReconnectDelayUsesFeishuConfig(t *testing.T) {
	runner := newGatewayWSRunner(LiveGatewayConfig{}, nil, nil)
	if d := runner.reconnectDelay(false); d < 0 || d >= 30*time.Second {
		t.Fatalf("initial delay without server config = %v", d)
	}
	if d := runner.reconnectDelay(true); d != 2*time.Minute {
		t.Fatalf("fallback interval = %v", d)
	}
	runner.setClientConfig(larkws.ClientConfig{ReconnectNonce: 25, ReconnectInterval: 90})
	delays := make(map[time.Duration]bool)
	for range 16 {
		d := runner.reconnectDelay(false)
		if d < 0 || d >= 25*time.Second {
			t.Fatalf("first reconnect delay = %v, want [0, 25s)", d)
		}
		delays[d] = true
	}
	if len(delays) == 1 {
		t.Fatal("independent disconnections all used a fixed delay")
	}
	if d := runner.reconnectDelay(true); d != 90*time.Second {
		t.Fatalf("failed reconnect delay = %v, want 90s", d)
	}
	runner.setClientConfig(larkws.ClientConfig{ReconnectInterval: 90})
	if d := runner.reconnectDelay(false); d != 0 {
		t.Fatalf("jitter disabled, got %v", d)
	}
}

// Two established connections are dropped independently. Neither should pay
// the 90-second interval reserved for a failed attempt to reconnect.
func TestGatewayWSEachDisconnectStartsNewRetryCycle(t *testing.T) {
	t.Parallel()
	server, _ := newGatewayHealthServer(t, func(conn *websocket.Conn, attempt int) {
		if attempt >= 3 {
			return
		}
		if _, err := readGatewayHealthFrame(conn); err != nil {
			return
		}
		// A pong can change the retry policy while the connection is alive.
		frame := larkws.Frame{
			Method:  int32(larkws.FrameTypeControl),
			Headers: larkws.Headers{{Key: larkws.HeaderType, Value: string(larkws.MessageTypePong)}},
			Payload: []byte(`{"ReconnectNonce":0,"ReconnectInterval":90}`),
		}
		if attempt == 1 {
			frame.Payload = []byte(`{"ReconnectNonce":1,"ReconnectInterval":90}`)
		}
		wire, err := frame.Marshal()
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, wire); err != nil {
			t.Error(err)
		}
	})
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	connections := 0
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "cycles", Domain: server.URL}, nil, func(state GatewayState, _ error) {
		if state == GatewayStateConnected {
			connections++
			if connections == 3 {
				cancel()
			}
		}
	})
	if err := runner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if connections != 3 {
		t.Fatalf("established %d connections, want 3 without an interval wait", connections)
	}
}

// A successful endpoint lookup alone must not reset the backoff. Both the
// rejected upgrade and a subsequent endpoint failure need the full interval.
func TestGatewayWSFailedReconnectKeepsInterval(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?service_id=1"
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{
			Url: wsURL, ClientConfig: &larkws.ClientConfig{ReconnectInterval: 1},
		}})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, req *http.Request) {
		if attempts.Load() == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err == nil {
			conn.Close()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	var failed time.Time
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "failures", Domain: server.URL}, nil, func(state GatewayState, _ error) {
		switch state {
		case GatewayStateDegraded:
			failed = time.Now()
		case GatewayStateConnecting:
			if n := attempts.Load(); n == 2 || n == 3 {
				if waited := time.Since(failed); waited < time.Second {
					t.Errorf("retry after attempt %d waited %v, want at least 1s", n, waited)
				}
			}
		case GatewayStateConnected:
			if attempts.Load() == 4 {
				cancel()
			}
		}
	})
	if err := runner.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 4 || ctx.Err() != context.Canceled {
		t.Fatalf("failed to reconnect after handshake and endpoint errors, attempts=%d, ctx=%v", attempts.Load(), ctx.Err())
	}
}

func TestGatewayWSHandshakeAuthRetry(t *testing.T) {
	for _, tc := range []struct {
		name, status, authCode string
		stop                   bool
	}{
		{"missing subcode", "514", "", false},
		{"server error", "514", "1000040343", false},
		{"invalid subcode", "514", "PRIVATE_VALUE", false},
		{"connection limit", "514", "1000040350", true},
		{"forbidden", "403", "", true},
		{"HTTP forbidden without handshake status", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			var attempts atomic.Int32
			mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{
					Url: "ws://" + r.Host + "/ws?service_id=1", ClientConfig: &larkws.ClientConfig{},
				}})
			})
			mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					w.Header().Set("Handshake-Status", tc.status)
					w.Header().Set("Handshake-Msg", "PRIVATE_MESSAGE")
					if tc.authCode != "" {
						w.Header().Set("Handshake-Autherrcode", tc.authCode)
					}
					// HTTP 403 must not override a retryable Feishu handshake status.
					w.WriteHeader(http.StatusForbidden)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err == nil {
					conn.Close()
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var connected bool
			var diagnostic string
			runner := newGatewayWSRunner(LiveGatewayConfig{Domain: server.URL}, nil, func(state GatewayState, err error) {
				if err != nil {
					diagnostic = gatewayWSErrorClass(err)
				}
				if state == GatewayStateConnected {
					connected = true
					cancel()
				}
			})
			err := runner.Run(ctx)
			if tc.stop {
				if !isGatewayAuthError(err) || attempts.Load() != 1 || connected {
					t.Fatalf("expected terminal auth failure, attempts=%d err=%v", attempts.Load(), err)
				}
			} else if err != nil || attempts.Load() != 2 || !connected {
				t.Fatalf("expected successful reconnect, attempts=%d err=%v", attempts.Load(), err)
			}
			if strings.Contains(diagnostic, "PRIVATE") || (tc.status == "514" && !strings.Contains(diagnostic, "514")) {
				t.Fatalf("unsafe or incomplete handshake diagnostic: %s", diagnostic)
			}
			if _, err := strconv.Atoi(tc.authCode); err == nil && !strings.Contains(diagnostic, tc.authCode) {
				t.Fatalf("missing numeric handshake subcode: %s", diagnostic)
			}
		})
	}
}
