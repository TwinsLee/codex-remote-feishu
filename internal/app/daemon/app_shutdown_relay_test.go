package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/relayws"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// Cancel Run just as SIGTERM does. A real wrapper acknowledges process.exit
// and closes its connection after cancellation, through the ingress queue.
func TestDaemonShutdownDrainsDisconnectAfterRunCancel(t *testing.T) {
	gateway := newLifecycleGateway()
	app := New("127.0.0.1:0", "127.0.0.1:0", gateway, agentproto.ServerIdentity{})
	addShutdownRelay(app)
	app.ingress.maxPerInstance = 1
	app.shutdownDrainTimeout = 300 * time.Millisecond
	app.shutdownDrainPoll = time.Millisecond
	app.sendAgentCommand = func(id string, cmd agentproto.Command) error {
		if cmd.Kind != agentproto.CommandProcessExit {
			t.Errorf("unexpected command %s", cmd.Kind)
			return nil
		}
		// Give the cancelled run loop a chance to stop before the callback.
		select {
		case <-app.ingress.done:
		case <-time.After(20 * time.Millisecond):
		}
		meta := relayws.ConnectionMeta{ConnectionID: 1}
		app.enqueueCommandAck(context.Background(), meta, id, agentproto.CommandAck{
			InstanceID: id, CommandID: cmd.CommandID, Accepted: true,
		})
		app.enqueueDisconnect(context.Background(), meta, id)
		return nil
	}
	app.stopProcess = func(pid int, _ time.Duration) error {
		t.Errorf("attempted to stop disconnected wrapper pid=%d", pid)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	select {
	case <-gateway.startedCh:
	case err := <-done:
		t.Fatalf("startup failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("gateway startup timed out")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not return")
	}
	if conn := app.currentRelayConnection("shutdown-relay"); conn != 0 {
		t.Fatalf("connection %d still registered after disconnect", conn)
	}
	select {
	case <-app.ingress.done:
	default:
		t.Fatal("ingress still running after shutdown")
	}
}

func TestDaemonShutdownDrainsOnlyOriginalConnection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		disconnect uint64
		replace    bool
		wantStops  int
	}{
		{"stale disconnect", 1, false, 1},
		{"silent wrapper", 0, false, 1},
		{"replacement during drain", 2, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := New(":0", ":0", newLifecycleGateway(), agentproto.ServerIdentity{})
			addShutdownRelay(app)
			app.rememberRelayConnectionWithPID("shutdown-relay", 2, 4242)
			app.startIngressPump(context.Background(), nil)
			app.shutdownDrainTimeout = 50 * time.Millisecond
			app.shutdownDrainPoll = time.Millisecond
			app.sendAgentCommand = func(id string, cmd agentproto.Command) error {
				if tc.replace {
					app.rememberRelayConnectionWithPID(id, 3, 4243)
				}
				if tc.disconnect != 0 {
					app.enqueueDisconnect(context.Background(), relayws.ConnectionMeta{ConnectionID: tc.disconnect}, id)
				}
				return nil
			}
			stops := 0
			app.stopProcess = func(pid int, _ time.Duration) error {
				if pid != 4242 {
					t.Errorf("unexpected stop pid=%d", pid)
				}
				stops++
				return nil
			}
			if err := app.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			if stops != tc.wantStops {
				t.Errorf("stop attempts=%d, want %d", stops, tc.wantStops)
			}
			want := uint64(2)
			if tc.replace {
				want = 3
			}
			if current := app.currentRelayConnection("shutdown-relay"); current != want {
				t.Errorf("wrong connection cleared: got %d want %d", current, want)
			}
		})
	}
}
