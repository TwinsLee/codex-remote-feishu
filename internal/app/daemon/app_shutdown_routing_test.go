package daemon

import (
	"context"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

type shutdownSoleGateway struct{ *lifecycleGateway }

func (*shutdownSoleGateway) Status() []feishu.GatewayStatus {
	return []feishu.GatewayStatus{{GatewayID: "bot-a"}}
}

func TestDaemonShutdownFreezesSoleGatewayFallbackBeforeFanout(t *testing.T) {
	gateway := &shutdownSoleGateway{newLifecycleGateway()}
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
	bindShutdownSurface(app, "a-legacy", "")
	bindShutdownSurface(app, "b-explicit", "bot-a")
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ops := gateway.snapshotOperations()
	if len(ops) != 2 {
		t.Fatalf("not all sole-bot notices delivered: %#v", ops)
	}
	for _, op := range ops {
		if op.GatewayID != "bot-a" {
			t.Fatalf("notice left fallback routing mutable at send time: %#v", op)
		}
	}
	if ops[0].SurfaceSessionID != "a-legacy" || ops[1].SurfaceSessionID != "b-explicit" {
		t.Fatalf("sole-bot fallback split the same bot into unordered workers: %#v", ops)
	}
}
