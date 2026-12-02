package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
)

func TestGatewayWSRecordsReceiptAndAckWithoutPayloadOrCredentials(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "gateway-log")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	previous := log.Writer()
	log.SetOutput(file)
	defer log.SetOutput(previous)
	payload := messageEventPayload(t, "PRIVATE_MESSAGE_MUST_NOT_BE_LOGGED")
	payload = bytes.Replace(payload, []byte(`"event_id":`), []byte(`"token":"PRIVATE_TOKEN_MUST_NOT_BE_LOGGED","event_id":`), 1)
	acked := make(chan int, 1)
	server, _ := newGatewayHealthServer(t, func(conn *websocket.Conn, _ int) {
		if writeGatewayHealthEvent(conn, "log-frame", payload) != nil {
			return
		}
		for {
			frame, err := readGatewayHealthFrame(conn)
			if err != nil {
				return
			}
			if larkws.Headers(frame.Headers).GetString(larkws.HeaderType) == string(larkws.MessageTypePing) {
				if writeGatewayHealthPong(conn) != nil {
					return
				}
				continue
			}
			var response larkws.Response
			if json.Unmarshal(frame.Payload, &response) == nil {
				acked <- response.StatusCode
			}
		}
	})
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway := NewLiveGateway(LiveGatewayConfig{GatewayID: "receipt-log", AppID: "test", AppSecret: "PRIVATE_APP_SECRET", BotOpenID: "ou_bot", Domain: server.URL})
	ended := make(chan error, 1)
	go func() {
		ended <- gateway.Start(ctx, func(context.Context, control.Action) *ActionResult { return nil })
	}()
	select {
	case code := <-acked:
		if code != http.StatusOK {
			t.Fatalf("unexpected ACK code: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("event was not acknowledged")
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not stop")
	}
	wire, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	text := string(wire)
	for _, expected := range []string{"feishu ws state:", "feishu ws received:", "feishu ws ack:", "evt-msg-1", "om-msg-1", "code=200"} {
		if !strings.Contains(text, expected) {
			t.Errorf("missing diagnostic evidence %q in %s", expected, text)
		}
	}
	for _, secret := range []string{"PRIVATE_MESSAGE_MUST_NOT_BE_LOGGED", "PRIVATE_TOKEN_MUST_NOT_BE_LOGGED", "PRIVATE_APP_SECRET"} {
		if strings.Contains(text, secret) {
			t.Errorf("diagnostic log leaked %q", secret)
		}
	}
}

func TestGatewayWSFailureLogsExcludeConnectionURLsAndPeerText(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "gateway-error-log")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	previous := log.Writer()
	log.SetOutput(file)
	defer log.SetOutput(previous)
	runner := newGatewayWSRunner(LiveGatewayConfig{GatewayID: "error-log"}, nil, nil)
	for _, failure := range []error{
		&url.Error{Op: "parse", URL: "wss://host:bad/ws?ticket=PRIVATE_URL_TOKEN", Err: errors.New("invalid port")},
		&websocket.CloseError{Code: 1011, Text: "PRIVATE_PEER_MESSAGE"},
		&gatewayRunnerError{code: "connect_failed", err: errors.New("PRIVATE_ENDPOINT_MESSAGE")},
	} {
		runner.emitState(GatewayStateDegraded, failure)
	}
	text, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"wss://", "PRIVATE_URL_TOKEN", "PRIVATE_PEER_MESSAGE", "PRIVATE_ENDPOINT_MESSAGE"} {
		if strings.Contains(string(text), private) {
			t.Errorf("failure log leaked %q", private)
		}
	}
	if !strings.Contains(string(text), "1011") || !strings.Contains(string(text), "connect_failed") {
		t.Errorf("failure classification lost useful public codes: %s", text)
	}
}
