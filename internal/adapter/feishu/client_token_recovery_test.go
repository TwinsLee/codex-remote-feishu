package feishu

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

func TestLarkClientRefreshesRejectedTokenAfterAbandonedAuthentication(t *testing.T) {
	for _, kind := range []struct {
		name      string
		tokenType larkcore.AccessTokenType
		path      string
		field     string
	}{
		{"tenant", larkcore.AccessTokenTypeTenant, larkcore.TenantAccessTokenInternalUrlPath, "tenant_access_token"},
		{"app", larkcore.AccessTokenTypeApp, larkcore.AppAccessTokenInternalUrlPath, "app_access_token"},
	} {
		for _, exit := range []string{"cancel", "deadline"} {
			t.Run(kind.name+"/"+exit, func(t *testing.T) {
				var auth, api atomic.Int32
				started, releaseOld := make(chan struct{}), make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == kind.path {
						n := auth.Add(1)
						if n == 1 {
							close(started)
							// Keep the old server handler alive after its caller exits.
							<-releaseOld
							return
						}
						_, _ = fmt.Fprintf(w, `{"code":0,%q:"recovered-%d","expire":7200}`, kind.field, n)
						return
					}
					api.Add(1)
					switch r.Header.Get("Authorization") {
					case "Bearer recovered-2":
						_, _ = w.Write([]byte(`{"code":99991663,"msg":"expired"}`))
					case "Bearer recovered-3":
						_, _ = w.Write([]byte(`{"code":0}`))
					default:
						t.Errorf("unexpected token after recovery: %q", r.Header.Get("Authorization"))
						_, _ = w.Write([]byte(`{"code":99991663}`))
					}
				}))
				defer server.Close()
				defer close(releaseOld)
				appID := tokenTestAppID(t)
				client := tokenTestClient(t, server, appID)
				ctx, cancel := context.WithCancel(context.Background())
				if exit == "deadline" {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				}
				defer cancel()
				first := make(chan error, 1)
				go func() {
					_, err := client.Get(ctx, "/test", nil, kind.tokenType)
					first <- err
				}()
				authTestWait(t, started)
				if exit == "cancel" {
					cancel()
				}
				wantErr := context.Canceled
				if exit == "deadline" {
					wantErr = context.DeadlineExceeded
				}
				if err := authTestWait(t, first); !errors.Is(err, wantErr) {
					t.Fatalf("abandoned caller error=%v, want %v", err, wantErr)
				}
				freshCtx, cancelFresh := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancelFresh()
				// A new SDK call must finish while the original handler is blocked,
				// and still perform the original rejected-token refresh correctly.
				resp, err := client.Get(freshCtx, "/test", nil, kind.tokenType)
				if err != nil || string(resp.RawBody) != `{"code":0}` {
					t.Fatalf("refresh after abandonment failed: response=%+v err=%v", resp, err)
				}
				warm := tokenTestClient(t, server, appID)
				resp, err = warm.Get(freshCtx, "/test", nil, kind.tokenType)
				if err != nil || string(resp.RawBody) != `{"code":0}` || auth.Load() != 3 || api.Load() != 3 {
					t.Fatalf("recovery lost cache/retry bounds: auth=%d api=%d response=%+v err=%v", auth.Load(), api.Load(), resp, err)
				}
			})
		}
	}
}
