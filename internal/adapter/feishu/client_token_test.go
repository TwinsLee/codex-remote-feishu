package feishu

import (
	"context"
	"fmt"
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

// Reusing a rejected cached token on the SDK's second attempt must fail this test.
func TestLarkClientRefreshesRejectedToken(t *testing.T) {
	for _, kind := range []struct {
		tokenType larkcore.AccessTokenType
		path      string
		field     string
	}{
		{larkcore.AccessTokenTypeTenant, larkcore.TenantAccessTokenInternalUrlPath, "tenant_access_token"},
		{larkcore.AccessTokenTypeApp, larkcore.AppAccessTokenInternalUrlPath, "app_access_token"},
	} {
		for _, code := range []int{99991663, 99991664, 99991671} {
			t.Run(fmt.Sprint(kind.tokenType, "/", code), func(t *testing.T) {
				var auth, calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == kind.path {
						_, _ = fmt.Fprintf(w, `{"code":0,%q:"token-%d","expire":7200}`, kind.field, auth.Add(1))
						return
					}
					calls.Add(1)
					if r.Header.Get("Authorization") == "Bearer token-1" {
						_, _ = fmt.Fprintf(w, `{"code":%d,"msg":"expired","details":"preserved"}`, code)
						return
					}
					_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
				}))
				defer server.Close()
				client := NewLarkClient(tokenTestAppID(t), "test-secret", lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(server.Client()))
				resp, err := client.Get(context.Background(), "/open-apis/test", nil, kind.tokenType)
				if err != nil {
					t.Fatal(err)
				}
				if string(resp.RawBody) != `{"code":0,"msg":"ok"}` || auth.Load() != 2 || calls.Load() != 2 {
					t.Fatalf("rejected token was not refreshed: body=%s auth=%d calls=%d", resp.RawBody, auth.Load(), calls.Load())
				}
			})
		}
	}
}

func TestLarkClientBoundsInvalidTokenRetryAndPreservesResponse(t *testing.T) {
	var auth, calls atomic.Int32
	const body = `{"code":99991663,"msg":"still expired","extra":{"retain":true}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == larkcore.TenantAccessTokenInternalUrlPath {
			_, _ = fmt.Fprintf(w, `{"code":0,"tenant_access_token":"invalid-%d","expire":7200}`, auth.Add(1))
			return
		}
		calls.Add(1)
		w.Header().Set("X-Test-Response", "preserved")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	resp, err := tokenTestClient(t, server, tokenTestAppID(t)).Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || auth.Load() != 2 || string(resp.RawBody) != body || resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Test-Response") != "preserved" {
		t.Fatalf("unbounded retry or modified response: auth=%d calls=%d resp=%+v", auth.Load(), calls.Load(), resp)
	}
}

func TestLarkClientDoesNotRefreshPermissionFailure(t *testing.T) {
	var auth, calls atomic.Int32
	const body = `{"code":99991672,"msg":"permission denied"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == larkcore.TenantAccessTokenInternalUrlPath {
			auth.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"valid","expire":7200}`))
			return
		}
		calls.Add(1)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := tokenTestClient(t, server, tokenTestAppID(t))
	for range 2 {
		resp, err := client.Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant)
		if err != nil || string(resp.RawBody) != body {
			t.Fatalf("permission response changed: resp=%+v err=%v", resp, err)
		}
	}
	if auth.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("permission failure refreshed/retried: auth=%d calls=%d", auth.Load(), calls.Load())
	}
}

func TestLarkClientPreservesExplicitTokens(t *testing.T) {
	for _, tokenType := range []larkcore.AccessTokenType{larkcore.AccessTokenTypeTenant, larkcore.AccessTokenTypeUser} {
		t.Run(string(tokenType), func(t *testing.T) {
			var auth atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "/auth/") {
					auth.Add(1)
				}
				if r.Header.Get("Authorization") != "Bearer explicit-token" {
					t.Errorf("explicit token replaced: %q", r.Header.Get("Authorization"))
				}
				_, _ = w.Write([]byte(`{"code":0}`))
			}))
			defer server.Close()
			option := larkcore.WithTenantAccessToken("explicit-token")
			if tokenType == larkcore.AccessTokenTypeUser {
				option = larkcore.WithUserAccessToken("explicit-token")
			}
			_, err := tokenTestClient(t, server, tokenTestAppID(t)).Get(context.Background(), "/test", nil, tokenType, option)
			if err != nil || auth.Load() != 0 {
				t.Fatalf("explicit token triggered auth: auth=%d err=%v", auth.Load(), err)
			}
		})
	}
}

type tokenOverrideCache struct{ calls atomic.Int32 }

func (c *tokenOverrideCache) Get(context.Context, string) (string, error) {
	c.calls.Add(1)
	return "caller-token", nil
}

func (c *tokenOverrideCache) Set(context.Context, string, string, time.Duration) error {
	c.calls.Add(1)
	return nil
}

func TestLarkClientConstructionPreservesStableCache(t *testing.T) {
	var auth atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == larkcore.TenantAccessTokenInternalUrlPath {
			auth.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"stable","expire":7200}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer stable" {
			t.Errorf("stable token overwritten: %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer server.Close()
	appID := tokenTestAppID(t)
	client := tokenTestClient(t, server, appID)
	if _, err := client.Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant); err != nil {
		t.Fatal(err)
	}
	var override tokenOverrideCache
	var workers sync.WaitGroup
	for range 24 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			other := tokenTestClient(t, server, appID, lark.WithTokenCache(&override))
			if _, err := other.Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant); err != nil {
				t.Error(err)
			}
		}()
		if _, err := client.Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant); err != nil {
			t.Fatal(err)
		}
	}
	workers.Wait()
	if auth.Load() != 1 || override.calls.Load() != 0 {
		t.Fatalf("client construction replaced/reset SDK cache: auth=%d override=%d", auth.Load(), override.calls.Load())
	}
}

func TestLarkClientIsolatesAppsAndIssuers(t *testing.T) {
	newIssuer := func(issuer string) (*httptest.Server, *atomic.Int32) {
		var auth atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == larkcore.TenantAccessTokenInternalUrlPath {
				auth.Add(1)
				_, _ = fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, issuer)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+issuer {
				t.Errorf("token crossed app/issuer boundary at %s: %q", issuer, r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		t.Cleanup(server.Close)
		return server, &auth
	}
	a, authA := newIssuer("issuer-a")
	b, authB := newIssuer("issuer-b")
	appID := tokenTestAppID(t)
	first := tokenTestClient(t, a, appID+"-shared")
	call := func(client *lark.Client) {
		t.Helper()
		if _, err := client.Get(context.Background(), "/test", nil, larkcore.AccessTokenTypeTenant); err != nil {
			t.Fatal(err)
		}
	}
	call(first)
	call(tokenTestClient(t, b, appID+"-other"))
	call(tokenTestClient(t, b, appID+"-shared"))
	call(first)
	if authA.Load() != 2 || authB.Load() != 2 {
		t.Fatalf("cross-issuer app must fetch its own token: a=%d b=%d", authA.Load(), authB.Load())
	}
}

func tokenTestClient(t *testing.T, server *httptest.Server, appID string, options ...lark.ClientOptionFunc) *lark.Client {
	t.Helper()
	base := []lark.ClientOptionFunc{lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(server.Client()), lark.WithLogLevel(larkcore.LogLevelError)}
	return NewLarkClient(appID, "test-secret", append(base, options...)...)
}

var tokenTestAppSequence atomic.Uint64

func tokenTestAppID(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s-%d", t.Name(), tokenTestAppSequence.Add(1))
}
