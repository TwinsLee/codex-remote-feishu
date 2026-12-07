package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Dropping UUID propagation or re-rendering the operation must change these wire assertions.
func TestReliableMessageRetriesKeepFrozenWirePayloadAndUUID(t *testing.T) {
	for _, reply := range []bool{false, true} {
		for _, kind := range []OperationKind{OperationSendText, OperationSendCard} {
			t.Run(fmt.Sprintf("%s/reply=%t", kind, reply), func(t *testing.T) {
				var bodies []map[string]any
				gateway := newReliableMessageTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode request: %v", err)
					}
					bodies = append(bodies, body)
					wantPath := "/open-apis/im/v1/messages"
					if reply {
						wantPath += "/om-anchor/reply"
					}
					if r.URL.Path != wantPath {
						t.Errorf("request path = %s, want %s", r.URL.Path, wantPath)
					}
					_, _ = io.WriteString(w, `{"code":0,"data":{"message_id":"om-delivered"}}`)
				}, true)
				operation := reliableMessageTestOperation()
				operation.Kind = kind
				if kind == OperationSendCard {
					operation.FrozenMessage = &FrozenMessage{MsgType: "interactive", Content: `{"elements":[{"tag":"markdown","content":"frozen"}]}`}
				}
				if reply {
					operation.ReplyToMessageID = "om-anchor"
				}
				operations := []Operation{operation}
				if err := gateway.Apply(t.Context(), operations); err == nil {
					t.Fatal("lost ACK must remain an error")
				}
				operations[0].Text = "changed after freeze"
				operations[0].CardBody = "changed after freeze"
				if err := gateway.Apply(t.Context(), operations); err != nil {
					t.Fatalf("retry: %v", err)
				}
				if len(bodies) != 2 {
					t.Fatalf("got %d calls, want two attempts on one API", len(bodies))
				}
				for i, body := range bodies {
					if body["uuid"] != "delivery-uuid" || body["msg_type"] != operation.FrozenMessage.MsgType || body["content"] != operation.FrozenMessage.Content {
						t.Errorf("attempt %d changed frozen payload or UUID: %#v", i, body)
					}
				}
				if operations[0].MessageID != "om-delivered" || gateway.messages["om-delivered"] != "surface-final" {
					t.Fatalf("ACK was not propagated and tracked: %#v", operations)
				}
			})
		}
	}
}

func TestReliableMessageRequiresMessageIDToAcknowledge(t *testing.T) {
	for _, response := range []string{`{"code":0}`, `{"code":0,"data":{}}`, `{"code":0,"data":{"message_id":" "}}`} {
		for _, reply := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reply=%t", response, reply), func(t *testing.T) {
				calls := 0
				gateway := newReliableMessageTestGateway(t, func(w http.ResponseWriter, _ *http.Request) {
					calls++
					_, _ = io.WriteString(w, response)
				}, false)
				operation := reliableMessageTestOperation()
				if reply {
					operation.ReplyToMessageID = "om-anchor"
				}
				if err := gateway.Apply(t.Context(), []Operation{operation}); err == nil {
					t.Fatal("success without a nonempty message_id must remain an error")
				}
				if calls != 1 {
					t.Fatalf("missing ACK triggered another send: %d calls", calls)
				}
			})
		}
	}
}

func TestReliableMessageNilResponseDoesNotAcknowledge(t *testing.T) {
	for _, reply := range []bool{false, true} {
		t.Run(fmt.Sprint(reply), func(t *testing.T) {
			gateway := NewLiveGateway(LiveGatewayConfig{GatewayID: "reliable", AppID: "cli_test"})
			gateway.createMessageFn = func(context.Context, string, string, string, string) (*larkim.CreateMessageResp, error) {
				if reply {
					t.Error("nil reply response triggered create")
				}
				return nil, nil
			}
			gateway.replyMessageFn = func(context.Context, string, string, string) (*larkim.ReplyMessageResp, error) {
				return nil, nil
			}
			operation := reliableMessageTestOperation()
			if reply {
				operation.ReplyToMessageID = "om-anchor"
			}
			if err := gateway.Apply(t.Context(), []Operation{operation}); err == nil {
				t.Fatal("nil response must remain an error")
			}
		})
	}
}

func TestReliableMessageRecalledReplyAnchorNeverCreates(t *testing.T) {
	calls := 0
	gateway := newReliableMessageTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/open-apis/im/v1/messages/om-anchor/reply" {
			t.Errorf("recalled reply changed API: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"code":230011,"msg":"message recalled"}`)
	}, false)
	operation := reliableMessageTestOperation()
	operation.ReplyToMessageID = "om-anchor"
	if err := gateway.Apply(t.Context(), []Operation{operation}); err == nil {
		t.Fatal("recalled anchor must remain failed for explicit recovery")
	}
	if calls != 1 {
		t.Fatalf("recalled anchor triggered %d calls", calls)
	}
}

func TestReliableMessageRejectsInvalidFrozenPayloadBeforeSending(t *testing.T) {
	for _, invalid := range []Operation{
		{Kind: OperationDeleteMessage, FrozenMessage: &FrozenMessage{MsgType: "text", Content: `{"text":"frozen"}`}},
		{Kind: OperationSendText},
		{Kind: OperationSendText, FrozenMessage: &FrozenMessage{MsgType: "image", Content: `{}`}},
		{Kind: OperationSendCard, FrozenMessage: &FrozenMessage{MsgType: "text", Content: `{}`}},
		{Kind: OperationSendCard, FrozenMessage: &FrozenMessage{MsgType: "interactive", Content: `broken`}},
		{Kind: OperationSendText, FrozenMessage: &FrozenMessage{MsgType: "text", Content: `null`}},
	} {
		t.Run(string(invalid.Kind)+fmt.Sprint(invalid.FrozenMessage), func(t *testing.T) {
			gateway := newReliableMessageTestGateway(t, func(_ http.ResponseWriter, _ *http.Request) {
				t.Error("invalid reliable operation reached the network")
			}, false)
			invalid.GatewayID, invalid.ExpectedAppID, invalid.DeliveryUUID = "reliable", "cli_test", "delivery-uuid"
			invalid.ChatID = "oc-final"
			if err := gateway.Apply(t.Context(), []Operation{invalid}); err == nil {
				t.Fatal("invalid reliable operation must fail")
			}
		})
	}
}

func TestFreezeMessageOperationCapturesRenderedTextAndCard(t *testing.T) {
	for _, operation := range []Operation{
		{Kind: OperationSendText, Text: "frozen"},
		{Kind: OperationSendText, Text: "**frozen**", TextMarkdown: true, AttentionUserID: "ou-test"},
		{Kind: OperationSendCard, CardTitle: "frozen title", CardBody: "frozen body"},
	} {
		frozen, err := FreezeMessageOperation(operation)
		if err != nil {
			t.Fatalf("freeze %s: %v", operation.Kind, err)
		}
		if !json.Valid([]byte(frozen.Content)) || !strings.Contains(frozen.Content, "frozen") {
			t.Fatalf("rendered content missing: %#v", frozen)
		}
		wantType := "text"
		if operation.Kind == OperationSendCard {
			wantType = "interactive"
		} else if operation.TextMarkdown {
			wantType = "post"
		}
		if frozen.MsgType != wantType {
			t.Fatalf("wire type = %q, want %q", frozen.MsgType, wantType)
		}
	}
	if _, err := FreezeMessageOperation(Operation{Kind: OperationUpdateCard}); err == nil {
		t.Fatal("freeze must reject non-send operations")
	}
}

func reliableMessageTestOperation() Operation {
	return Operation{
		Kind: OperationSendText, GatewayID: "reliable", ExpectedAppID: "cli_test",
		SurfaceSessionID: "surface-final", ChatID: "oc-final", DeliveryUUID: "delivery-uuid",
		FrozenMessage: &FrozenMessage{MsgType: "text", Content: `{"text":"frozen"}`},
	}
}

type reliableMessageACKDropTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	drop bool
}

func (transport *reliableMessageACKDropTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	transport.mu.Lock()
	drop := transport.drop && strings.HasPrefix(request.URL.Path, "/open-apis/im/v1/messages")
	if drop {
		transport.drop = false
	}
	transport.mu.Unlock()
	if drop && err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, errors.New("simulated ACK loss after accepted message")
	}
	return response, err
}

func newReliableMessageTestGateway(t *testing.T, handler http.HandlerFunc, dropACK bool) *LiveGateway {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == larkcore.TenantAccessTokenInternalUrlPath {
			_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"fake-token","expire":7200}`)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	clientHTTP := server.Client()
	clientHTTP.Transport = &reliableMessageACKDropTransport{base: clientHTTP.Transport, drop: dropACK}
	client := NewLarkClient("cli_test_"+t.Name(), "fake-secret", lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(clientHTTP))
	gateway := NewLiveGateway(LiveGatewayConfig{GatewayID: "reliable", AppID: "cli_test", AppSecret: "fake-secret", Domain: server.URL})
	gateway.broker = NewFeishuCallBroker("reliable", client)
	current := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	gateway.broker.now = func() time.Time { return current }
	gateway.broker.sleep = func(_ context.Context, wait time.Duration) error { current = current.Add(wait); return nil }
	return gateway
}
