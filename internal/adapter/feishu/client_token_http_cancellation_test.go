package feishu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type authHTTPFunc func(*http.Request) (*http.Response, error)

func (f authHTTPFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

type authAdmissionContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (c *authAdmissionContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func authTestResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func authTestWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("authentication lifecycle did not advance")
		var zero T
		return zero
	}
}

func authTestRequest(group *larkAuthFlights, base authHTTPFunc, ctx context.Context, joined chan<- struct{}) <-chan error {
	result := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(&tokenWaitContext{Context: ctx, joined: joined}, http.MethodPost, "https://auth.invalid/token", strings.NewReader(`{"secret":"same"}`))
		resp, err := group.do(req, base, time.Minute)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			err = readErr
			if string(body) != "fresh" {
				err = fmt.Errorf("unexpected authentication body: %q", body)
			}
		}
		result <- err
	}()
	return result
}

func TestLarkAuthLastWaiterCancellationRetiresFetch(t *testing.T) {
	for _, waiters := range []int{1, 3} {
		t.Run(fmt.Sprint(waiters), func(t *testing.T) {
			group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
			started := make(chan context.Context, 1)
			releaseOld := make(chan struct{})
			defer close(releaseOld)
			var calls atomic.Int32
			base := authHTTPFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					started <- req.Context()
					// An uncooperative transport can finish after cancellation.
					<-releaseOld
					return authTestResponse("abandoned"), nil
				}
				return authTestResponse("fresh"), nil
			})
			joined := make(chan struct{}, waiters)
			results, cancels := make([]<-chan error, waiters), make([]context.CancelFunc, waiters)
			for i := range waiters {
				ctx, cancel := context.WithCancel(context.Background())
				cancels[i] = cancel
				defer cancel()
				results[i] = authTestRequest(group, base, ctx, joined)
				authTestWait(t, joined)
			}
			fetchContext := authTestWait(t, started)
			for i, cancel := range cancels {
				cancel()
				if err := authTestWait(t, results[i]); !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled waiter returned %v", err)
				}
				if i < waiters-1 && fetchContext.Err() != nil {
					t.Fatal("a remaining waiter lost its shared authentication request")
				}
			}
			authTestWait(t, fetchContext.Done())
			fresh := authTestRequest(group, base, context.Background(), joined)
			if err := authTestWait(t, fresh); err != nil {
				t.Fatalf("new caller inherited abandoned authentication: %v", err)
			}
			if calls.Load() != 2 {
				t.Fatalf("fresh caller did not start exactly one new fetch: %d", calls.Load())
			}
		})
	}
}

func TestLarkAuthAbandonedCompletionDoesNotRemoveReplacement(t *testing.T) {
	group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
	oldRelease, newRelease := make(chan struct{}), make(chan struct{})
	oldStarted := make(chan struct{})
	newStarted := make(chan struct{})
	var releaseOld, releaseNew sync.Once
	unblockOld := func() { releaseOld.Do(func() { close(oldRelease) }) }
	unblockNew := func() { releaseNew.Do(func() { close(newRelease) }) }
	defer unblockOld()
	defer unblockNew()
	var calls atomic.Int32
	base := authHTTPFunc(func(req *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			close(oldStarted)
			<-oldRelease
		case 2:
			close(newStarted)
			<-newRelease
		default:
			return nil, errors.New("old completion removed a live replacement")
		}
		return authTestResponse("fresh"), nil
	})
	joined := make(chan struct{}, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := authTestRequest(group, base, ctx, joined)
	authTestWait(t, joined)
	authTestWait(t, oldStarted)
	// Capture only the completion barrier, so the later caller runs after cleanup.
	group.mu.Lock()
	var oldDone <-chan struct{}
	for _, flight := range group.active {
		oldDone = flight.done
	}
	group.mu.Unlock()
	cancel()
	if err := authTestWait(t, old); !errors.Is(err, context.Canceled) {
		t.Fatalf("old waiter error: %v", err)
	}
	second := authTestRequest(group, base, context.Background(), joined)
	authTestWait(t, joined)
	authTestWait(t, newStarted)
	unblockOld()
	authTestWait(t, oldDone)
	third := authTestRequest(group, base, context.Background(), joined)
	authTestWait(t, joined)
	unblockNew()
	for _, result := range []<-chan error{second, third} {
		if err := authTestWait(t, result); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("replacement was not shared: %d fetches", calls.Load())
	}
}

func TestLarkAuthCancellationRacingCompletionLeavesNoAbandonedFetch(t *testing.T) {
	for range 64 {
		group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
		finish := make(chan struct{})
		var calls atomic.Int32
		base := authHTTPFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				select {
				case <-finish:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return authTestResponse("fresh"), nil
		})
		joined := make(chan struct{}, 2)
		ctx, cancel := context.WithCancel(context.Background())
		first := authTestRequest(group, base, ctx, joined)
		authTestWait(t, joined)
		var racers sync.WaitGroup
		racers.Add(2)
		go func() { defer racers.Done(); cancel() }()
		go func() { defer racers.Done(); close(finish) }()
		racers.Wait()
		if err := authTestWait(t, first); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation/completion race returned %v", err)
		}
		group.mu.Lock()
		active := len(group.active)
		group.mu.Unlock()
		if active != 0 {
			t.Fatal("completed/canceled sole caller left an active authentication fetch")
		}
		if err := authTestWait(t, authTestRequest(group, base, context.Background(), joined)); err != nil {
			t.Fatalf("subsequent caller failed after cancellation/completion race: %v", err)
		}
	}
}

func TestLarkAuthAlreadyCanceledCallerDoesNotStartFetch(t *testing.T) {
	group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
	var calls atomic.Int32
	base := authHTTPFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return authTestResponse("fresh"), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	joined := make(chan struct{}, 1)
	request, _ := http.NewRequestWithContext(&tokenWaitContext{Context: ctx, joined: joined}, http.MethodPost, "https://auth.invalid/token", strings.NewReader(`{"secret":"same"}`))
	if _, err := group.do(request, base, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("already canceled request returned %v", err)
	}
	group.mu.Lock()
	active := len(group.active)
	group.mu.Unlock()
	if active != 0 || calls.Load() != 0 {
		t.Fatalf("already canceled request started authentication: active=%d calls=%d", active, calls.Load())
	}
	select {
	case <-joined:
		t.Fatal("already canceled caller was admitted to a fetch")
	default:
	}
}

func TestLarkAuthCancellationWhileWaitingForAdmissionDoesNotStartFetch(t *testing.T) {
	group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
	joined := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checked := make(chan struct{})
	probe := &authAdmissionContext{Context: &tokenWaitContext{Context: ctx, joined: joined}, checked: checked}
	request, _ := http.NewRequestWithContext(probe, http.MethodPost, "https://auth.invalid/token", strings.NewReader(`{"secret":"same"}`))
	base := authHTTPFunc(func(*http.Request) (*http.Response, error) { return authTestResponse("fresh"), nil })
	result := make(chan error, 1)
	group.mu.Lock()
	go func() { _, err := group.do(request, base, time.Second); result <- err }()
	// Err captured nil, but admission is blocked by the mutex. Cancel before
	// releasing it; the caller must re-check cancellation at admission.
	select {
	case <-checked:
	case <-time.After(3 * time.Second):
		group.mu.Unlock()
		t.Fatal("caller never reached admission")
	}
	cancel()
	group.mu.Unlock()
	if err := authTestWait(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller canceled during admission returned %v", err)
	}
	select {
	case <-joined:
		t.Fatal("caller canceled while queued was admitted to authentication")
	default:
	}
}

func TestLarkAuthNewWaiterRacingLastCancellationIsNotCanceled(t *testing.T) {
	for range 64 {
		group := &larkAuthFlights{active: make(map[larkAuthKey]*larkAuthFlight)}
		finish, started := make(chan struct{}), make(chan struct{}, 2)
		base := authHTTPFunc(func(req *http.Request) (*http.Response, error) {
			started <- struct{}{}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-finish:
				return authTestResponse("fresh"), nil
			}
		})
		joined := make(chan struct{}, 2)
		ctx, cancel := context.WithCancel(context.Background())
		first := authTestRequest(group, base, ctx, joined)
		authTestWait(t, joined)
		authTestWait(t, started)
		var racers sync.WaitGroup
		racers.Add(2)
		var next <-chan error
		go func() { defer racers.Done(); cancel() }()
		go func() {
			defer racers.Done()
			next = authTestRequest(group, base, context.Background(), joined)
		}()
		authTestWait(t, joined)
		racers.Wait()
		close(finish)
		if err := authTestWait(t, first); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old caller returned %v", err)
		}
		if err := authTestWait(t, next); err != nil {
			t.Fatalf("new caller canceled by departing waiter: %v", err)
		}
	}
}
