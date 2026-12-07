package feishu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

// Done reports when the waiter has joined a flight and reached its wait select.
// This avoids sleeps when coordinating concurrent HTTP fetches in these tests.
type tokenWaitContext struct {
	context.Context
	joined chan<- struct{}
	once   sync.Once
}

func (c *tokenWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { c.joined <- struct{}{} })
	return c.Context.Done()
}

func TestLarkClientCoalescesSDKAuthentication(t *testing.T) {
	for _, prefix := range []string{"", "/proxy"} {
		t.Run("base"+prefix, func(t *testing.T) {
			const waiters = 8
			var calls atomic.Int32
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, larkcore.TenantAccessTokenInternalUrlPath) {
					calls.Add(1)
					<-release
					_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"sdk-shared","expire":7200}`))
					return
				}
				if r.Header.Get("Authorization") != "Bearer sdk-shared" {
					t.Errorf("wrong SDK bearer: %q", r.Header.Get("Authorization"))
				}
				_, _ = w.Write([]byte(`{"code":0}`))
			}))
			defer server.Close()
			client := tokenTestClient(t, server, tokenTestAppID(t), lark.WithOpenBaseUrl(server.URL+prefix))
			joined, results := make(chan struct{}, waiters), make(chan error, waiters)
			for range waiters {
				go func() {
					ctx := &tokenWaitContext{Context: context.Background(), joined: joined}
					_, err := client.Get(ctx, "/test", nil, larkcore.AccessTokenTypeTenant)
					results <- err
				}()
			}
			for range waiters {
				<-joined
			}
			close(release)
			for range waiters {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("SDK auth burst fetched %d times for base prefix %q", calls.Load(), prefix)
			}
		})
	}
}

func TestLarkAuthCoalescesFetchWithIndependentResponseBodies(t *testing.T) {
	const waiters = 12
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Test", "original")
		_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"shared","expire":7200}`))
	}))
	defer server.Close()
	group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
	joined := make(chan struct{}, waiters)
	results := make(chan *http.Response, waiters)
	errors := make(chan error, waiters)
	for range waiters {
		go func() {
			ctx := &tokenWaitContext{Context: context.Background(), joined: joined}
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/auth", strings.NewReader(`{"app_id":"app","app_secret":"secret"}`))
			resp, err := group.do(req, server.Client(), time.Second)
			results <- resp
			errors <- err
		}()
	}
	for range waiters {
		<-joined
	}
	close(release)
	for i := 0; i < waiters; i++ {
		resp, err := <-results, <-errors
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != `{"code":0,"tenant_access_token":"shared","expire":7200}` || resp.Header.Get("X-Test") != "original" {
			t.Fatalf("waiter response consumed/mutated: body=%s err=%v headers=%v", body, err, resp.Header)
		}
		resp.Header.Set("X-Test", "changed")
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent auth burst fetched %d times", calls.Load())
	}
}

func TestLarkAuthCancellationDoesNotPoisonOtherWaiter(t *testing.T) {
	for _, canceled := range []string{"leader", "follower"} {
		t.Run(canceled, func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				<-release
				_, _ = w.Write([]byte(`{"code":0}`))
			}))
			defer server.Close()
			group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
			joined := make(chan struct{}, 2)
			canceledCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			leader, follower := context.Background(), context.Background()
			if canceled == "leader" {
				leader = canceledCtx
			} else {
				follower = canceledCtx
			}
			request := func(ctx context.Context) <-chan error {
				result := make(chan error, 1)
				go func() {
					req, _ := http.NewRequestWithContext(&tokenWaitContext{Context: ctx, joined: joined}, http.MethodPost, server.URL+"/auth", strings.NewReader(`{"secret":"same"}`))
					resp, err := group.do(req, server.Client(), time.Second)
					if err == nil {
						body, readErr := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						err = readErr
						if string(body) != `{"code":0}` {
							err = fmt.Errorf("wrong shared body: %s", body)
						}
					}
					result <- err
				}()
				return result
			}
			leaderResult := request(leader)
			<-joined
			followerResult := request(follower)
			<-joined
			cancel()
			canceledResult, healthyResult := leaderResult, followerResult
			if canceled == "follower" {
				canceledResult, healthyResult = followerResult, leaderResult
			}
			if err := <-canceledResult; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled waiter error=%v", err)
			}
			close(release)
			if err := <-healthyResult; err != nil {
				t.Fatalf("healthy waiter poisoned by cancellation: %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("cancellation duplicated auth fetch: %d", calls.Load())
			}
		})
	}
}

func TestLarkAuthNamespacesEndpointAndCredentials(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer server.Close()
	group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
	joined, done := make(chan struct{}, 3), make(chan error, 3)
	for _, entry := range []struct{ endpoint, body string }{
		{"/auth?issuer=a", `{"secret":"a"}`},
		{"/auth?issuer=b", `{"secret":"a"}`},
		{"/auth?issuer=a", `{"secret":"b"}`},
	} {
		go func(endpoint, body string) {
			req, _ := http.NewRequestWithContext(&tokenWaitContext{Context: context.Background(), joined: joined}, http.MethodPost, server.URL+endpoint, strings.NewReader(body))
			resp, err := group.do(req, server.Client(), time.Second)
			if err == nil {
				_ = resp.Body.Close()
			}
			done <- err
		}(entry.endpoint, entry.body)
	}
	for range 3 {
		<-joined
	}
	close(release)
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("distinct auth credentials/endpoints shared a fetch: %d", calls.Load())
	}
}

func TestLarkClientPreservesRequestTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	client := NewLarkClient(tokenTestAppID(t), "secret", lark.WithOpenBaseUrl(server.URL), lark.WithReqTimeout(20*time.Millisecond), lark.WithLogLevel(larkcore.LogLevelError))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	_, err := client.Get(ctx, "/test", nil, larkcore.AccessTokenTypeTenant)
	if err == nil || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("configured auth request timeout was ignored: %v", err)
	}
}
