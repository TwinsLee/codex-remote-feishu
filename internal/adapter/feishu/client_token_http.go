package feishu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

var sharedLarkAuthFlights = &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}

type larkTokenHTTPClient struct {
	base    larkcore.HttpClient
	appID   string
	cache   *larkTokenCache
	auth    *larkAuthFlights
	timeout time.Duration
}

func (c *larkTokenHTTPClient) Do(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && (strings.HasSuffix(req.URL.Path, larkcore.TenantAccessTokenInternalUrlPath) || strings.HasSuffix(req.URL.Path, larkcore.AppAccessTokenInternalUrlPath)) {
		return c.auth.do(req, c.base, c.timeout)
	}
	resp, err := c.base.Do(req)
	if err != nil || resp == nil || resp.Body == nil || !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return resp, err
	}
	bearer := strings.Fields(req.Header.Get("Authorization"))
	if len(bearer) != 2 || !strings.EqualFold(bearer[0], "Bearer") {
		return resp, nil
	}
	const inspectLimit = 1024 * 1024
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, inspectLimit+1))
	reader := io.Reader(io.MultiReader(bytes.NewReader(body), resp.Body))
	if readErr != nil {
		reader = io.MultiReader(bytes.NewReader(body), &larkBodyReadError{err: readErr})
	}
	resp.Body = &larkBufferedBody{Reader: reader, Closer: resp.Body}
	var result struct {
		Code int `json:"code"`
	}
	if readErr == nil && len(body) <= inspectLimit && json.Unmarshal(body, &result) == nil {
		switch result.Code {
		case 99991663, 99991664, 99991671:
			c.cache.reject(c.appID, bearer[1])
		}
	}
	// Preserve the response. SDK doRequest owns its existing two-attempt retry.
	return resp, nil
}

type larkBufferedBody struct {
	io.Reader
	io.Closer
}

type larkBodyReadError struct{ err error }

func (r *larkBodyReadError) Read([]byte) (int, error) { return 0, r.err }

type larkAuthKey struct {
	endpoint string
	body     [sha256.Size]byte
}

type larkAuthFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int // guarded by larkAuthFlights.mu
	resp    *http.Response
	body    []byte
	err     error
}

type larkAuthFlights struct {
	mu     sync.Mutex
	active map[larkAuthKey]*larkAuthFlight
}

func (g *larkAuthFlights) do(req *http.Request, base larkcore.HttpClient, timeout time.Duration) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	key := larkAuthKey{normalizeLarkEndpoint(req.URL.String()), sha256.Sum256(body)}
	g.mu.Lock()
	// Cancellation can happen while this caller waits for admission.
	if err := req.Context().Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	flight, ok := g.active[key]
	if !ok {
		flight = &larkAuthFlight{done: make(chan struct{})}
		g.active[key] = flight
		// Callers share the fetch while at least one is still waiting. A single
		// cancellation must not abort it for the remaining callers.
		if timeout <= 0 || timeout > defaultLarkRequestTimeout {
			timeout = defaultLarkRequestTimeout
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), timeout)
		flight.cancel = cancel
		fetch := req.Clone(ctx)
		fetch.Body = io.NopCloser(bytes.NewReader(body))
		go g.fetch(key, flight, fetch, base, cancel)
	}
	flight.waiters++
	g.mu.Unlock()
	defer g.release(key, flight)
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		resp := *flight.resp
		resp.Header = flight.resp.Header.Clone()
		resp.Trailer = flight.resp.Trailer.Clone()
		resp.Request = req
		resp.Body = io.NopCloser(bytes.NewReader(flight.body))
		return &resp, nil
	}
}

func (g *larkAuthFlights) release(key larkAuthKey, flight *larkAuthFlight) {
	g.mu.Lock()
	flight.waiters--
	retire := flight.waiters == 0 && g.active[key] == flight
	if retire {
		// Retire before canceling: new callers must not join an abandoned fetch,
		// even if its transport takes time to notice cancellation.
		delete(g.active, key)
	}
	g.mu.Unlock()
	if retire {
		flight.cancel()
	}
}

func (g *larkAuthFlights) fetch(key larkAuthKey, flight *larkAuthFlight, req *http.Request, base larkcore.HttpClient, cancel context.CancelFunc) {
	defer cancel()
	flight.resp, flight.err = base.Do(req)
	if flight.err == nil {
		flight.body, flight.err = io.ReadAll(flight.resp.Body)
		_ = flight.resp.Body.Close()
	}
	g.mu.Lock()
	// A retired fetch can finish after a new fetch for the same key starts.
	if g.active[key] == flight {
		delete(g.active, key)
	}
	close(flight.done)
	g.mu.Unlock()
}

func normalizeLarkEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawQuery = u.Query().Encode()
	return u.String()
}
