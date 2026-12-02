package wrapper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/execlaunch"
)

func TestMacOSPredictionHTTPPreservesRequestAndResponseBytes(t *testing.T) {
	body := []byte{0, 1, 127, 128, 255, '\n'}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		got, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || !bytes.Equal(got, body) {
			t.Errorf("method/body = %s %v", r.Method, got)
		}
		values := strings.Split(r.Header.Get("X-Test-Values"), ",")
		if r.Header.Get("Authorization") != "Bearer fake-local-token" || len(values) != 2 || strings.TrimSpace(values[0]) != "first" || strings.TrimSpace(values[1]) != "second" {
			t.Error("request headers were not preserved")
		}
		w.Header().Set("X-Fixture", "binary")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer fake-local-token")
	request.Header["X-Test-Values"] = []string{"first", "second"}
	response, err := newPredictionHTTPClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("X-Fixture") != "binary" || !bytes.Equal(got, body) {
		t.Fatalf("response status/header/body = %d %v %v, error %v", response.StatusCode, response.Header, got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("request count = %d", calls.Load())
	}
}

func TestMacOSPredictionHTTPDoesNotFollowRedirects(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			targetCalls.Add(1)
			return
		}
		status, _ := strconv.Atoi(r.URL.Query().Get("status"))
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "original redirect body")
	}))
	defer origin.Close()
	client := newPredictionHTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, destination := range []struct{ name, endpoint string }{
			{"same-host", origin.URL + "/target"},
			{"cross-host", strings.Replace(target.URL, "127.0.0.1", "localhost", 1) + "/target"},
		} {
			t.Run(fmt.Sprintf("%d/%s", status, destination.name), func(t *testing.T) {
				endpoint := fmt.Sprintf("%s/redirect?status=%d&to=%s", origin.URL, status, url.QueryEscape(destination.endpoint))
				request, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader("fake-post-body"))
				request.Header.Set("Authorization", "Bearer fake-local-token")
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				if response.StatusCode != status || string(body) != "original redirect body" || response.Header.Get("Location") != destination.endpoint {
					t.Fatalf("redirect status/body = %d %q", response.StatusCode, body)
				}
				if targetCalls.Load() != 0 {
					t.Fatal("native transport followed a redirect")
				}
			})
		}
	}
}

func TestMacOSPredictionHTTPPreservesBearerUnauthorizedOnce(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, challenge := range []string{"", `Bearer error="invalid_token"`} {
			t.Run(method+"/"+challenge, func(t *testing.T) {
				wantBody := ""
				var requestBody io.Reader
				if method == http.MethodPost {
					wantBody = "fake-request-body"
					requestBody = strings.NewReader(wantBody)
				}
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					body, _ := io.ReadAll(r.Body)
					if r.Method != method || string(body) != wantBody || r.Header.Get("Authorization") != "Bearer fake-local-token" {
						t.Error("unauthorized request changed method, body or Bearer header")
					}
					if challenge != "" {
						w.Header().Set("WWW-Authenticate", challenge)
					}
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, "original unauthorized body")
				}))
				defer server.Close()
				request, _ := http.NewRequest(method, server.URL, requestBody)
				request.Header.Set("Authorization", "Bearer fake-local-token")
				response, err := newPredictionHTTPClient().Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				if response.StatusCode != 401 || string(body) != "original unauthorized body" || calls.Load() != 1 {
					t.Fatalf("unauthorized status/body/calls = %d %q %d", response.StatusCode, body, calls.Load())
				}
			})
		}
	}
}

func TestMacOSPredictionHTTPRejectsUntrustedTLS(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	response, err := newPredictionHTTPClient().Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, errPredictionNativeHTTP) || calls.Load() != 0 {
		t.Fatalf("untrusted TLS error/calls = %v %d", err, calls.Load())
	}
}

func TestMacOSPredictionHTTPDoesNotReuseCookiesOrCache(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cookie") != "" {
			t.Error("native shared cookie storage was used")
		}
		w.Header().Set("Set-Cookie", "fixture=private; Path=/")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, "fresh fixture")
	}))
	defer server.Close()
	client := newPredictionHTTPClient()
	for i := 0; i < 2; i++ {
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if calls.Load() != 2 {
		t.Fatalf("shared native cache reused a response: calls=%d", calls.Load())
	}
}

func TestMacOSPredictionHTTPKeepsOneSameAccountRefresh(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"is_enabled":false,"prompt":"official","prompt_version":"5","prediction_reasoning_effort":"high"}`)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	runtime := newBackendRuntime(Config{Backend: agentproto.BackendCodex, InstanceID: "instance"}).(*codexBackendRuntime)
	t.Cleanup(runtime.CancelPredictions)
	runtime.predictions = newTestPredictionRuntime()
	native := newPredictionHTTPClient().Transport
	// Keep protocol/auth orchestration intact; redirect this test's requests to
	// its local fixture before they enter the real native HTTP transport.
	runtime.predictions.httpClient = &http.Client{Transport: predictionRoundTrip(func(request *http.Request) (*http.Response, error) {
		local := request.Clone(request.Context())
		local.URL.Scheme, local.URL.Host, local.Host = endpoint.Scheme, endpoint.Host, endpoint.Host
		return native.RoundTrip(local)
	})}
	frames := make(chan []byte, 16)
	events := predictionEventRecorder{make(chan []agentproto.Event, 4)}
	runtime.HandlePrediction(context.Background(), predictionRequest(), frames, events)
	predictionAuthenticate(t, runtime, frames, "user", "account", false)
	refresh := predictionFrame(t, frames)
	if refresh["method"] != "getAuthStatus" || refresh["params"].(map[string]any)["refreshToken"] != true {
		t.Fatal("native HTTP 401 did not reach the existing token refresh")
	}
	predictionReply(t, runtime, refresh, map[string]any{"authMethod": "chatgpt", "authToken": predictionToken(t, "user", "account")})
	select {
	case <-events.events:
	case <-time.After(5 * time.Second):
		t.Fatal("native HTTP token refresh left prediction pending")
	}
	if calls.Load() != 2 || len(frames) != 0 {
		t.Fatalf("requests=%d pending RPCs=%d; want one request and one refreshed retry", calls.Load(), len(frames))
	}
}

func TestMacOSPredictionHTTPCancellationStopsOwnedHelper(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	result := make(chan error, 1)
	go func() {
		response, err := newPredictionHTTPClient().Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		result <- err
	}()
	select {
	case <-arrived:
	case err := <-result:
		t.Fatalf("request failed before reaching fixture: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("native request did not reach fixture")
	}
	output, err := execlaunch.Command("/bin/ps", "-axo", "pid=,ppid=,comm=").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == strconv.Itoa(os.Getpid()) && strings.HasSuffix(fields[2], "/osascript") {
			pid, _ = strconv.Atoi(fields[0])
		}
	}
	if pid == 0 {
		t.Fatal("request did not use an owned native helper")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request left helper running")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("owned helper survived cancellation: %v", err)
	}
}
