package feishu

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
)

func startDeliveryHealthController(t *testing.T) (*MultiGatewayController, *fakeGatewayRuntime) {
	t.Helper()
	c := NewMultiGatewayController()
	runtime := newFakeGatewayRuntime("app-1")
	c.newGateway = func(GatewayAppConfig) gatewayRuntime { return runtime }
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.UpsertApp(ctx, GatewayAppConfig{GatewayID: "app-1", AppID: "cli_test", AppSecret: "test-secret", Enabled: true}); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx, func(context.Context, control.Action) *ActionResult { return nil }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("controller did not stop")
		}
	})
	waitFakeGatewayStarted(t, runtime)
	return c, runtime
}

func applyHealthCard(c *MultiGatewayController) error {
	return c.Apply(context.Background(), []Operation{{GatewayID: "app-1", Kind: OperationUpdateCard, MessageID: "om-progress"}})
}

func TestGatewayDeliveryHealthSuccessClearsOutboundFailure(t *testing.T) {
	c, runtime := startDeliveryHealthController(t)
	connectedAt := c.Status()[0].LastConnectedAt
	runtime.applyFn = func(context.Context, []Operation) error { return errors.New("patch code=2200") }
	if err := applyHealthCard(c); err == nil {
		t.Fatal("expected delivery failure")
	}
	if status := c.Status()[0]; status.State != GatewayStateDegraded || status.LastError == "" {
		t.Fatalf("missing outbound failure: %#v", status)
	}
	runtime.applyFn = nil
	if err := applyHealthCard(c); err != nil {
		t.Fatal(err)
	}
	status := c.Status()[0]
	if status.State != GatewayStateConnected || status.LastError != "" {
		t.Fatalf("successful delivery did not recover health: %#v", status)
	}
	if !status.LastConnectedAt.Equal(connectedAt) {
		t.Fatal("HTTP delivery must not change the WebSocket connection timestamp")
	}
}

func TestGatewayDeliveryHealthSuccessPreservesTransportFailure(t *testing.T) {
	c, runtime := startDeliveryHealthController(t)
	runtime.applyFn = func(context.Context, []Operation) error { return errors.New("patch failed") }
	_ = applyHealthCard(c)
	runtime.emitState(GatewayStateDegraded, errors.New("websocket heartbeat timeout"))
	runtime.applyFn = nil
	if err := applyHealthCard(c); err != nil {
		t.Fatal(err)
	}
	if status := c.Status()[0]; status.State != GatewayStateDegraded || status.LastError != "websocket heartbeat timeout" {
		t.Fatalf("delivery concealed transport failure: %#v", status)
	}
	runtime.emitState(GatewayStateConnected, nil)
	if status := c.Status()[0]; status.State != GatewayStateConnected || status.LastError != "" {
		t.Fatalf("transport recovery did not clear its own error: %#v", status)
	}
}

func TestGatewayDeliveryHealthConnectedHookPreservesOutboundFailure(t *testing.T) {
	c, runtime := startDeliveryHealthController(t)
	runtime.applyFn = func(context.Context, []Operation) error { return errors.New("patch failed") }
	_ = applyHealthCard(c)
	runtime.emitState(GatewayStateConnected, nil)
	if status := c.Status()[0]; status.State != GatewayStateDegraded || status.LastError != "patch failed" {
		t.Fatalf("WebSocket connection concealed outbound failure: %#v", status)
	}
}

func TestGatewayDeliveryHealthNoopCannotRecoverDelivery(t *testing.T) {
	c, runtime := startDeliveryHealthController(t)
	runtime.applyFn = func(context.Context, []Operation) error { return errors.New("patch failed") }
	_ = applyHealthCard(c)
	runtime.applyFn = nil
	if err := c.Apply(context.Background(), []Operation{{GatewayID: "app-1", Kind: OperationAddReaction}}); err != nil {
		t.Fatal(err)
	}
	if status := c.Status()[0]; status.State != GatewayStateDegraded || status.LastError != "patch failed" {
		t.Fatalf("non-message operation concealed delivery failure: %#v", status)
	}
}

func TestGatewayDeliveryHealthRetiringRuntimeStaysStopped(t *testing.T) {
	c, _ := startDeliveryHealthController(t)
	// Pause the real stop transition before its callback-drain/cleanup phase.
	c.mu.Lock()
	c.retireWorkerLocked(c.workers["app-1"])
	c.mu.Unlock()
	if err := applyHealthCard(c); err != nil {
		t.Fatal(err)
	}
	if status := c.Status()[0]; status.State != GatewayStateStopped {
		t.Fatalf("delivery revived a retiring runtime: %#v", status)
	}
}

func TestGatewayDeliveryHealthVerificationPreservesRuntimeError(t *testing.T) {
	c, runtime := startDeliveryHealthController(t)
	runtime.applyFn = func(context.Context, []Operation) error { return errors.New("patch failed") }
	_ = applyHealthCard(c)
	server := newGatewayWSTestServer(t, gatewayWSTestServerConfig{})
	defer server.Close()
	result, err := c.Verify(context.Background(), GatewayAppConfig{GatewayID: "app-1", AppID: "cli_verify", AppSecret: "test-secret", Domain: server.URL})
	if err != nil || !result.Connected {
		t.Fatalf("isolated verification failed: %v, %#v", err, result)
	}
	status := c.Status()[0]
	if status.State != GatewayStateDegraded || status.LastError != "patch failed" || status.LastVerifiedAt.IsZero() {
		t.Fatalf("credential verification concealed runtime error: %#v", status)
	}
}

func TestGatewayDeliveryHealthOrdersConcurrentResults(t *testing.T) {
	for _, olderFails := range []bool{false, true} {
		name := "older_success_cannot_clear_new_failure"
		if olderFails {
			name = "older_failure_cannot_replace_new_success"
		}
		t.Run(name, func(t *testing.T) {
			c, runtime := startDeliveryHealthController(t)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseCall := func() { once.Do(func() { close(release) }) }
			t.Cleanup(releaseCall)
			runtime.applyFn = func(_ context.Context, operations []Operation) error {
				older := operations[0].MessageID == "om-older"
				if older {
					close(started)
					<-release
				}
				if older == olderFails {
					return errors.New("patch failed")
				}
				return nil
			}
			done := make(chan error, 1)
			go func() {
				done <- c.Apply(context.Background(), []Operation{{GatewayID: "app-1", Kind: OperationUpdateCard, MessageID: "om-older"}})
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("older delivery did not start")
			}
			_ = applyHealthCard(c)
			releaseCall()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("older delivery did not finish")
			}
			status := c.Status()[0]
			if olderFails && (status.State != GatewayStateConnected || status.LastError != "") {
				t.Fatalf("late older failure changed current health: %#v", status)
			}
			if !olderFails && (status.State != GatewayStateDegraded || status.LastError != "patch failed") {
				t.Fatalf("late older success changed current health: %#v", status)
			}
		})
	}
}

func TestGatewayDeliveryHealthIgnoresRetiredRuntimeResults(t *testing.T) {
	for _, olderFails := range []bool{false, true} {
		name := "old_success"
		if olderFails {
			name = "old_failure"
		}
		t.Run(name, func(t *testing.T) {
			c, runtime := startDeliveryHealthController(t)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseCall := func() { once.Do(func() { close(release) }) }
			t.Cleanup(releaseCall)
			runtime.applyFn = func(context.Context, []Operation) error {
				close(started)
				<-release
				if olderFails {
					return errors.New("retired gateway error")
				}
				return nil
			}
			done := make(chan error, 1)
			go func() { done <- applyHealthCard(c) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("old runtime call did not start")
			}
			replacement := newFakeGatewayRuntime("app-1")
			c.newGateway = func(GatewayAppConfig) gatewayRuntime { return replacement }
			if err := c.UpsertApp(context.Background(), GatewayAppConfig{GatewayID: "app-1", AppID: "cli_new", AppSecret: "test-new-secret", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			waitFakeGatewayStarted(t, replacement)
			if !olderFails {
				replacement.applyFn = func(context.Context, []Operation) error { return errors.New("new gateway error") }
				_ = applyHealthCard(c)
			}
			releaseCall()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("retired runtime call did not finish")
			}
			status := c.Status()[0]
			if olderFails && (status.State != GatewayStateConnected || status.LastError != "") {
				t.Fatalf("retired error changed new gateway: %#v", status)
			}
			if !olderFails && (status.State != GatewayStateDegraded || status.LastError != "new gateway error") {
				t.Fatalf("retired success changed new gateway: %#v", status)
			}
		})
	}
}
