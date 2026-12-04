package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

func TestPatchMessageDiagnosticsRecordsOnlyResponseMetadata(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         int
		headerLogID  string
		bodyLogID    string
		transportErr error
		want         []string
	}{
		{
			name: "business error is not retried", code: 2200, headerLogID: "header-log-2200", bodyLogID: "body-log-2200",
			want: []string{`result=api_error`, `http_status=200`, `api_code=2200`, `request_id="request-1"`, `log_id="header-log-2200"`},
		},
		{
			name: "body log id fallback", code: 2200, bodyLogID: "body-log-fallback",
			want: []string{`result=api_error`, `http_status=200`, `api_code=2200`, `request_id="request-1"`, `log_id="body-log-fallback"`},
		},
		{
			name: "success", headerLogID: "header-log-success",
			want: []string{`result=ok`, `http_status=200`, `api_code=0`, `request_id="request-1"`, `log_id="header-log-success"`},
		},
		{
			name: "transport failure", transportErr: errors.New("PRIVATE_TRANSPORT_ERROR"),
			want: []string{`result=transport_error`, `http_status=unknown`, `api_code=unknown`, `request_id=""`, `log_id=""`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway, output, hits := newPatchDiagnosticsGateway(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(larkcore.HttpHeaderKeyRequestId, "request-1")
				w.Header().Set(larkcore.HttpHeaderKeyLogId, tc.headerLogID)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": tc.code, "msg": "PRIVATE_PLATFORM_MESSAGE",
					"error": map[string]any{"log_id": tc.bodyLogID, "details": []map[string]string{{"key": "private", "value": "PRIVATE_RESPONSE_BODY"}}},
				})
			}, tc.transportErr)
			_, err := gateway.patchMessage(context.Background(), "om-diagnostic-1", "PRIVATE_CARD_CONTENT")
			if (err != nil) != (tc.code != 0 || tc.transportErr != nil) {
				t.Fatalf("unexpected error presence: %v", err)
			}
			if hits.Load() != 1 {
				t.Fatalf("PATCH attempts = %d, want 1", hits.Load())
			}
			lines := patchDiagnosticLines(output.String())
			if len(lines) != 1 {
				t.Fatalf("diagnostic lines = %d, want 1; output=%q", len(lines), output.String())
			}
			for _, field := range append(tc.want, `gateway="patch-diagnostics"`, `api=im.v1.message.patch`, `message_id="om-diagnostic-1"`, `sdk_call_attempt=1`, `started_at=`, `elapsed_ms=`, `call_id=`) {
				if !strings.Contains(lines[0], field) {
					t.Errorf("diagnostic missing %q: %s", field, lines[0])
				}
			}
			stamp := regexp.MustCompile(`\bstarted_at=([^\s]+)`).FindStringSubmatch(lines[0])
			if len(stamp) != 2 {
				t.Fatal("diagnostic missing precise SDK call start timestamp")
			}
			if _, err := time.Parse(time.RFC3339Nano, stamp[1]); err != nil || !strings.HasSuffix(stamp[1], "Z") {
				t.Errorf("started_at must be RFC3339Nano in UTC: %q", stamp[1])
			}
			for _, secret := range []string{"PRIVATE_CARD_CONTENT", "PRIVATE_PLATFORM_MESSAGE", "PRIVATE_RESPONSE_BODY", "PRIVATE_APP_SECRET", "PRIVATE_ACCESS_TOKEN", "PRIVATE_TRANSPORT_ERROR"} {
				if strings.Contains(output.String(), secret) {
					t.Errorf("diagnostic leaked %q", secret)
				}
			}
		})
	}
}

func TestPatchMessageDiagnosticsCorrelatesRateLimitAttempts(t *testing.T) {
	var calls atomic.Int32
	gateway, output, hits := newPatchDiagnosticsGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("x-ogw-ratelimit-reset", "0.2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":99991400,"msg":"limited"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}, nil)
	_, err := gateway.patchMessage(context.Background(), "om-rate-limit", "PRIVATE_CARD_CONTENT")
	if err != nil {
		t.Fatalf("rate limit retry failed: %v", err)
	}
	lines := patchDiagnosticLines(output.String())
	if hits.Load() != 2 || len(lines) != 2 {
		t.Fatalf("PATCH attempts=%d diagnostic lines=%d, want 2 each", hits.Load(), len(lines))
	}
	ids := patchDiagnosticIDs(output.String())
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Fatalf("retry call IDs = %v, want one shared call ID", ids)
	}
	for i, fields := range [][]string{
		{`sdk_call_attempt=1`, `result=api_error`, `http_status=429`, `api_code=99991400`},
		{`sdk_call_attempt=2`, `result=ok`, `http_status=200`, `api_code=0`},
	} {
		for _, field := range fields {
			if !strings.Contains(lines[i], field) {
				t.Errorf("attempt %d missing %q: %s", i+1, field, lines[i])
			}
		}
	}
}

func TestPatchMessageDiagnosticsUsesDistinctCallIDs(t *testing.T) {
	gateway, output, hits := newPatchDiagnosticsGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}, nil)
	for range 2 {
		if _, err := gateway.patchMessage(context.Background(), "om-same-card", "PRIVATE_CARD_CONTENT"); err != nil {
			t.Fatal(err)
		}
	}
	ids := patchDiagnosticIDs(output.String())
	if hits.Load() != 2 || len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("separate PATCH calls must have distinct IDs: attempts=%d IDs=%v", hits.Load(), ids)
	}
}

func TestPatchMessageDiagnosticsControllerRecoversThroughRealSDK(t *testing.T) {
	var calls atomic.Int32
	gateway, output, hits := newPatchDiagnosticsGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"code":2200,"msg":"Internal Error"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}, nil)
	controller := NewMultiGatewayController()
	controller.workers["patch-diagnostics"] = &gatewayWorker{
		config:  GatewayAppConfig{GatewayID: "patch-diagnostics", Enabled: true},
		status:  GatewayStatus{GatewayID: "patch-diagnostics", State: GatewayStateConnected},
		runtime: gateway, generation: 1, transportState: GatewayStateConnected,
	}
	operation := Operation{GatewayID: "patch-diagnostics", Kind: OperationUpdateCard, MessageID: "om-real-progress", CardBody: "PRIVATE_CARD_CONTENT"}
	if err := controller.Apply(context.Background(), []Operation{operation}); err == nil {
		t.Fatal("expected first HTTP 2200 delivery to fail")
	}
	if status := controller.Status()[0]; status.State != GatewayStateDegraded || status.LastError == "" {
		t.Fatalf("missing outbound failure state: %#v", status)
	}
	if err := controller.Apply(context.Background(), []Operation{operation}); err != nil {
		t.Fatalf("later delivery failed: %v", err)
	}
	if status := controller.Status()[0]; status.State != GatewayStateConnected || status.LastError != "" {
		t.Fatalf("successful delivery did not recover health: %#v", status)
	}
	ids := patchDiagnosticIDs(output.String())
	if hits.Load() != 2 || len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("want exactly two independently correlated PATCH calls: hits=%d IDs=%v", hits.Load(), ids)
	}
}

type patchDiagnosticsTransport struct {
	base http.RoundTripper
	err  error
	hits *atomic.Int32
}

func (t patchDiagnosticsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPatch {
		t.hits.Add(1)
		if t.err != nil {
			return nil, t.err
		}
	}
	return t.base.RoundTrip(r)
}

func newPatchDiagnosticsGateway(t *testing.T, handler http.HandlerFunc, transportErr error) (*LiveGateway, *bytes.Buffer, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case larkcore.TenantAccessTokenInternalUrlPath:
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","tenant_access_token":"PRIVATE_ACCESS_TOKEN","expire":7200}`))
		default:
			if r.Method != http.MethodPatch || !strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.Error(w, "unexpected", http.StatusNotFound)
				return
			}
			handler(w, r)
		}
	}))
	t.Cleanup(server.Close)
	clientHTTP := server.Client()
	clientHTTP.Transport = patchDiagnosticsTransport{base: clientHTTP.Transport, err: transportErr, hits: &hits}
	client := NewLarkClient("cli_"+t.Name(), "PRIVATE_APP_SECRET", lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(clientHTTP), lark.WithReqTimeout(3*time.Second))
	gateway := NewLiveGateway(LiveGatewayConfig{GatewayID: "patch-diagnostics"})
	gateway.broker = NewFeishuCallBroker("patch-diagnostics", client)
	current := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	gateway.broker.now = func() time.Time { return current }
	gateway.broker.sleep = func(_ context.Context, wait time.Duration) error { current = current.Add(wait); return nil }
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return gateway, &output, &hits
}

func patchDiagnosticLines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "feishu patch call:") {
			lines = append(lines, line)
		}
	}
	return lines
}

func patchDiagnosticIDs(output string) []string {
	var ids []string
	for _, match := range regexp.MustCompile(`\bcall_id=([^\s]+)`).FindAllStringSubmatch(output, -1) {
		ids = append(ids, match[1])
	}
	return ids
}
