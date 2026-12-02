package wrapper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPredictionBackendRequestUsesTransportForBothOfficialCalls(t *testing.T) {
	t.Setenv("CODEX_API_BASE_URL", "")
	t.Setenv("CODEX_API_ENDPOINT", "")
	calls := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "Bearer fake-native-token" || r.Header.Get("Originator") != "codex_desktop" {
			t.Error("official request headers were not preserved")
		}
		_, _ = io.WriteString(w, `{"fixture":true}`)
	}))
	defer server.Close()
	p := newTestPredictionRuntime()
	p.httpClient = newPredictionHTTPClient()
	routing := predictionRouting{BackendOrigin: server.URL}
	for _, request := range []struct{ method, path string }{
		{http.MethodGet, "/wham/predictions/config"},
		{http.MethodPost, "/wham/statsig/bootstrap"},
	} {
		raw, err := p.predictionBackendRequest(context.Background(), "fake-native-token", predictionIdentity{}, routing, request.method, request.path, nil)
		if err != nil || string(raw) != `{"fixture":true}` {
			t.Fatalf("official request response = %q, error %v", raw, err)
		}
		if call := <-calls; call != request.method+" /backend-api"+request.path {
			t.Fatalf("official request = %s", call)
		}
	}
}

func TestPredictionBackendRequestMapsBearerUnauthorizedOnce(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "expired fixture token")
	}))
	defer server.Close()
	p := newTestPredictionRuntime()
	p.httpClient = newPredictionHTTPClient()
	_, err := p.predictionBackendRequest(context.Background(), "fake-native-token", predictionIdentity{}, predictionRouting{BackendOrigin: server.URL}, http.MethodGet, "/wham/predictions/config", nil)
	if !errors.Is(err, errPredictionConfigUnauthorized) || calls.Load() != 1 {
		t.Fatalf("unauthorized mapping/calls = %v %d", err, calls.Load())
	}
}
