package feishu

import (
	"context"
	"net/http"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
)

func TestReliableMessageControllerRejectsStaleIdentityBeforeSending(t *testing.T) {
	for _, test := range []struct {
		name               string
		gatewayID          string
		expectedAppID      string
		expectedGeneration uint64
	}{
		{name: "application switched", gatewayID: "reliable", expectedAppID: "cli_old", expectedGeneration: 8},
		{name: "same application runtime recreated", gatewayID: "reliable", expectedAppID: "cli_test", expectedGeneration: 7},
		{name: "missing explicit gateway", expectedAppID: "cli_test", expectedGeneration: 8},
		{name: "missing expected application", gatewayID: "reliable", expectedGeneration: 8},
		{name: "missing gateway cannot use sole gateway", gatewayID: "deleted", expectedAppID: "cli_test", expectedGeneration: 8},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := newFakeGatewayRuntime("reliable")
			controller := NewMultiGatewayController()
			controller.workers["reliable"] = &gatewayWorker{
				config:  GatewayAppConfig{GatewayID: "reliable", AppID: "cli_test", Enabled: true},
				runtime: runtime, generation: 8,
			}
			operation := reliableMessageTestOperation()
			operation.GatewayID, operation.ExpectedAppID = test.gatewayID, test.expectedAppID
			operation.ExpectedGeneration = test.expectedGeneration
			if err := controller.Apply(t.Context(), []Operation{operation}); err == nil {
				t.Fatal("stale or missing identity must fail before sending")
			}
			if len(runtime.applyCallsSnapshot()) != 0 {
				t.Fatal("rejected delivery reached runtime")
			}
		})
	}
}

func TestReliableMessageIdentitySnapshotPinsRuntimeAndApp(t *testing.T) {
	controller := NewMultiGatewayController()
	runtime := newFakeGatewayRuntime("reliable")
	worker := &gatewayWorker{config: GatewayAppConfig{GatewayID: "reliable", AppID: "cli_test", Enabled: true}, runtime: runtime, generation: 8}
	controller.workers["reliable"] = worker
	identity, err := controller.MessageDeliveryIdentity("reliable")
	if err != nil || identity.AppID != "cli_test" || identity.Generation != 8 {
		t.Fatalf("identity = %#v, %v", identity, err)
	}
	resolution := controller.resolveGatewayTarget(eventcontract.ExplicitTarget("reliable", ""), gatewayTargetRequireRuntime)
	worker.config.AppID, worker.generation = "cli_new", 9
	if resolution.AppID != "cli_test" || resolution.Generation != 8 || resolution.Runtime != runtime {
		t.Fatalf("resolved target drifted after configuration change: %#v", resolution)
	}
	worker.runtime = nil
	if _, err := controller.MessageDeliveryIdentity("reliable"); err == nil {
		t.Fatal("identity must not authorize a delivery without a runtime")
	}
	if _, err := controller.MessageDeliveryIdentity("deleted"); err == nil {
		t.Fatal("unknown gateway identity must fail")
	}
}

func TestReliableMessageInFlightKeepsResolvedRuntime(t *testing.T) {
	controller := NewMultiGatewayController()
	oldRuntime := newFakeGatewayRuntime("reliable")
	newRuntime := newFakeGatewayRuntime("reliable")
	entered, release := make(chan struct{}), make(chan struct{})
	oldRuntime.applyFn = func(_ context.Context, operations []Operation) error {
		close(entered)
		<-release
		operations[0].MessageID = "om-old-runtime"
		return nil
	}
	worker := &gatewayWorker{config: GatewayAppConfig{GatewayID: "reliable", AppID: "cli_test", Enabled: true}, runtime: oldRuntime, generation: 8}
	controller.workers["reliable"] = worker
	operation := reliableMessageTestOperation()
	operation.ExpectedGeneration = 8
	operations := []Operation{operation}
	done := make(chan error, 1)
	go func() { done <- controller.Apply(t.Context(), operations) }()
	<-entered
	controller.mu.Lock()
	worker.config.AppID, worker.runtime, worker.generation = "cli_new", newRuntime, 9
	controller.mu.Unlock()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("in-flight old request should finish: %v", err)
	}
	if len(newRuntime.applyCallsSnapshot()) != 0 || operations[0].MessageID != "om-old-runtime" {
		t.Fatalf("in-flight delivery retargeted: %#v", operations)
	}
	if err := controller.Apply(t.Context(), []Operation{operation}); err == nil {
		t.Fatal("a retry must reject the new identity")
	}
}

func TestReliableMessageLiveGatewayRejectsWrongApplication(t *testing.T) {
	gateway := newReliableMessageTestGateway(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("mismatched application reached network")
	}, false)
	identity, err := gateway.MessageDeliveryIdentity("reliable")
	if err != nil || identity.AppID != "cli_test" || identity.Generation != 0 {
		t.Fatalf("identity = %#v, %v", identity, err)
	}
	if _, err := gateway.MessageDeliveryIdentity("other"); err == nil {
		t.Fatal("LiveGateway identity accepted another gateway")
	}
	for _, appID := range []string{"cli_old", ""} {
		operation := reliableMessageTestOperation()
		operation.ExpectedAppID = appID
		if err := gateway.Apply(t.Context(), []Operation{operation}); err == nil {
			t.Fatalf("expected application %q must fail", appID)
		}
	}
}
