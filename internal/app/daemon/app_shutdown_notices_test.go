package daemon

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/app/daemon/surfaceresume"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

type shutdownNoticeGateway struct {
	apply func(context.Context, []feishu.Operation) error
}

func (g *shutdownNoticeGateway) Start(ctx context.Context, _ feishu.ActionHandler) error {
	<-ctx.Done()
	return nil
}

func (g *shutdownNoticeGateway) Apply(ctx context.Context, operations []feishu.Operation) error {
	return g.apply(ctx, operations)
}

func bindShutdownSurface(app *App, id, gatewayID string) {
	app.service.MaterializeSurface(id, gatewayID, "chat-"+id, "user-"+id)
	app.service.Surface(id).AttachedInstanceID = "instance-" + id
}

func TestDaemonShutdownNotifiesOnlyRetainedTargets(t *testing.T) {
	tests := []struct {
		name string
		set  func(*state.SurfaceConsoleRecord)
		want bool
	}{
		{"detached", func(*state.SurfaceConsoleRecord) {}, false},
		{"instance without thread", func(s *state.SurfaceConsoleRecord) { s.AttachedInstanceID = "inst" }, true},
		{"selected thread", func(s *state.SurfaceConsoleRecord) { s.SelectedThreadID = "thread" }, true},
		{"retained workspace", func(s *state.SurfaceConsoleRecord) { s.ClaimedWorkspaceKey = "/work/project" }, true},
		{"new thread ready", func(s *state.SurfaceConsoleRecord) { s.PreparedThreadCWD = "/work/project" }, true},
		{"empty pending launch", func(s *state.SurfaceConsoleRecord) { s.PendingHeadless = &state.HeadlessLaunchRecord{} }, false},
		{"pending workspace", func(s *state.SurfaceConsoleRecord) {
			s.PendingHeadless = &state.HeadlessLaunchRecord{WorkspaceKey: "/work/project"}
		}, true},
		{"abandoning old target", func(s *state.SurfaceConsoleRecord) { s.AttachedInstanceID = "inst"; s.Abandoning = true }, false},
		{"group with target", func(s *state.SurfaceConsoleRecord) { s.AttachedInstanceID = "inst" }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gateway := newLifecycleGateway()
			app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
			id := "feishu:bot:user:user-1"
			if tc.name == "group with target" {
				id = "feishu:bot:chat:room-1"
			}
			app.service.MaterializeSurface(id, "bot", "chat-1", "user-1")
			tc.set(app.service.Surface(id))
			if err := app.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := len(gateway.snapshotOperations()) != 0
			if got != tc.want {
				t.Fatalf("shutdown notice delivered=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestDaemonShutdownRetainsRecoveryTargetUntilExplicitDetach(t *testing.T) {
	for _, kind := range []control.ActionKind{"", control.ActionDetach, control.ActionWorkspaceDetach} {
		t.Run(string(kind), func(t *testing.T) {
			stateDir := t.TempDir()
			putSurfaceResumeStateForTest(t, stateDir, surfaceresume.Entry{
				SurfaceSessionID: "surface", GatewayID: "bot", ChatID: "chat-1", ActorUserID: "user-1",
				ProductMode: "normal", Backend: "codex", ResumeThreadID: "thread", ResumeWorkspaceKey: "/work/project",
			})
			gateway := newLifecycleGateway()
			app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
			app.configureSurfaceResumeStateLocked(stateDir)
			if kind != "" {
				app.HandleAction(context.Background(), control.Action{
					Kind: kind, SurfaceSessionID: "surface", GatewayID: "bot", ChatID: "chat-1", ActorUserID: "user-1",
				})
			}
			before := len(gateway.snapshotOperations())
			if err := app.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := len(gateway.snapshotOperations()) - before
			want := 0
			if kind == "" {
				want = 1
			}
			if got != want {
				t.Fatalf("shutdown delivered %d notices, want %d", got, want)
			}
		})
	}
}

func TestDaemonShutdownStartsAllBotNoticesWithoutWaitingForFirst(t *testing.T) {
	var mu sync.Mutex
	started := 0
	allStarted := make(chan struct{})
	delivered := map[string]feishu.Operation{}
	gateway := &shutdownNoticeGateway{apply: func(ctx context.Context, ops []feishu.Operation) error {
		mu.Lock()
		started++
		if started == 8 {
			close(allStarted)
		}
		mu.Unlock()
		select {
		case <-allStarted:
		case <-ctx.Done():
			return ctx.Err()
		}
		mu.Lock()
		defer mu.Unlock()
		for i := range ops {
			ops[i].MessageID = "sent-" + ops[i].GatewayID
			delivered[ops[i].GatewayID] = ops[i]
		}
		return nil
	}}
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
	app.shutdownGracePeriod = 300 * time.Millisecond
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("bot-%d", i)
		bindShutdownSurface(app, id, id)
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 8 {
		t.Fatalf("only %d/8 bot notices delivered; first bot blocked later bots", len(delivered))
	}
	for id, op := range delivered {
		if op.SurfaceSessionID != id || op.ReceiveID != "chat-"+id || op.ReceiveIDType != "chat_id" {
			t.Fatalf("notice routed to wrong target: %#v", op)
		}
		if op.Kind != feishu.OperationSendCard || op.CardTitle != "系统提示" {
			t.Fatalf("notice lost its card projection: %#v", op)
		}
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if started != 8 {
		t.Fatalf("repeated Shutdown sent duplicate notices: %d calls", started)
	}
}

func addShutdownRelay(app *App) {
	app.service.UpsertInstance(&state.InstanceRecord{
		InstanceID: "shutdown-relay", Source: "headless", Managed: true, PID: 4242,
		Online: true, Threads: map[string]*state.ThreadRecord{},
	})
	app.rememberRelayConnectionWithPID("shutdown-relay", 1, 4242)
}

func TestDaemonShutdownSendsNoticesWhileRelayDrains(t *testing.T) {
	drainStarted := make(chan struct{})
	gateway := &shutdownNoticeGateway{apply: func(ctx context.Context, _ []feishu.Operation) error {
		select {
		case <-drainStarted:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
	bindShutdownSurface(app, "surface", "bot")
	addShutdownRelay(app)
	app.shutdownDrainTimeout = 100 * time.Millisecond
	app.shutdownDrainPoll = time.Millisecond
	app.sendAgentCommand = func(string, agentproto.Command) error {
		close(drainStarted)
		return nil
	}
	// The relay exits only after its user's shutdown notice has been attempted.
	originalApply := gateway.apply
	gateway.apply = func(ctx context.Context, ops []feishu.Operation) error {
		err := originalApply(ctx, ops)
		app.markRelayConnectionDropped("shutdown-relay", 1)
		return err
	}
	forced := false
	app.stopProcess = func(int, time.Duration) error { forced = true; return nil }
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if forced {
		t.Fatal("relay drain waited for its timeout before starting shutdown notices")
	}
}

func TestDaemonShutdownSharesBudgetAcrossDrainAndGatewayStop(t *testing.T) {
	app := New(":0", ":0", newLifecycleGateway(), agentproto.ServerIdentity{})
	addShutdownRelay(app)
	app.shutdownGracePeriod = 80 * time.Millisecond
	app.shutdownDrainTimeout = 60 * time.Millisecond
	app.shutdownDrainPoll = time.Millisecond
	app.gatewayStopTimeout = 200 * time.Millisecond
	app.sendAgentCommand = func(string, agentproto.Command) error { return nil }
	app.stopProcess = func(int, time.Duration) error { return nil }
	app.setGatewayRuntime(func() {}, make(chan struct{}))
	start := time.Now()
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 180*time.Millisecond {
		t.Fatalf("shutdown phases restarted their budgets: elapsed=%s", elapsed)
	}
}

func TestDaemonShutdownDrainDoesNotRestartBudgetAfterExitCommands(t *testing.T) {
	app := New(":0", ":0", newLifecycleGateway(), agentproto.ServerIdentity{})
	addShutdownRelay(app)
	app.shutdownGracePeriod = 100 * time.Millisecond
	app.shutdownDrainTimeout = 100 * time.Millisecond
	app.shutdownDrainPoll = time.Millisecond
	app.sendAgentCommand = func(string, agentproto.Command) error { time.Sleep(80 * time.Millisecond); return nil }
	app.stopProcess = func(int, time.Duration) error { return nil }
	start := time.Now()
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 160*time.Millisecond {
		t.Fatalf("exit command time was not deducted from drain budget: %s", elapsed)
	}
}

func TestDaemonShutdownNoticeSnapshotSurvivesRoutingChanges(t *testing.T) {
	gateway := newLifecycleGateway()
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
	bindShutdownSurface(app, "surface", "original-bot")
	deliveries := app.beginShutdownNotices()
	surface := app.service.Surface("surface")
	surface.GatewayID, surface.ChatID, surface.ActorUserID = "other-bot", "other-chat", "other-user"
	app.waitShutdownNotices(app.startShutdownNotices(deliveries))
	operations := gateway.snapshotOperations()
	if len(operations) != 1 || operations[0].GatewayID != "original-bot" || operations[0].ReceiveID != "chat-surface" {
		t.Fatalf("shutdown notice followed mutable routing: %#v", operations)
	}
	if surface.SurfaceMessageSeq != 0 || len(surface.SurfaceMessages) != 0 {
		t.Fatal("shutdown worker wrote back into live service state")
	}
}

func TestDaemonShutdownPreservesOrderWithinBot(t *testing.T) {
	firstStarted, otherDelivered := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var delivered []string
	gateway := &shutdownNoticeGateway{apply: func(ctx context.Context, ops []feishu.Operation) error {
		id := ops[0].SurfaceSessionID
		switch id {
		case "a-first":
			close(firstStarted)
			select {
			case <-otherDelivered:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "b-other":
			select {
			case <-firstStarted:
			case <-ctx.Done():
				return ctx.Err()
			}
			close(otherDelivered)
		}
		mu.Lock()
		delivered = append(delivered, id)
		mu.Unlock()
		return nil
	}}
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})
	app.shutdownGracePeriod = 300 * time.Millisecond
	bindShutdownSurface(app, "a-first", "bot-a")
	bindShutdownSurface(app, "a-second", "bot-a")
	bindShutdownSurface(app, "b-other", "bot-b")
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	first, second := -1, -1
	for i, id := range delivered {
		if id == "a-first" {
			first = i
		}
		if id == "a-second" {
			second = i
		}
	}
	if len(delivered) != 3 || first < 0 || second <= first {
		t.Fatalf("bot notices were blocked or reordered: %#v", delivered)
	}
}
