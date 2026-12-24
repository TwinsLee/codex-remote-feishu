package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kxn/codex-remote-feishu/internal/adapter/codex"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

type recalledReadGateway struct{ *finalDeliveryGateway }

func (g recalledReadGateway) MessageRecalled(_ context.Context, _, id string, _ bool) bool {
	return id == "om_source" && len(g.accepted) > 0
}

func TestFinalDeliveryReadState(t *testing.T) {
	const (
		current = `{"firstUnread":{"type":"turn","turnId":"turn-1"},"revision":"rev-1"}`
		manual  = `{"firstUnread":{"type":"threadStart"},"revision":"rev-2"}`
	)
	for _, tc := range []struct {
		name, snapshot, status string
		want                   int
	}{
		{"delivered", current, "completed", 1},
		{"older", `{"firstUnread":{"type":"turn","turnId":"older"},"revision":"rev-1"}`, "completed", 0},
		{"manual", manual, "completed", 0},
		{"read", `{"firstUnread":null,"revision":"rev-0"}`, "completed", 0},
		{"no_revision", `{"firstUnread":{"type":"turn","turnId":"turn-1"}}`, "completed", 0},
		{"unavailable", "", "completed", 0},
		{"manual_during_send", current, "completed", 0},
		{"next_turn", current, "completed", 0},
		{"restarted", current, "completed", 0},
		{"recalled_during_send", current, "completed", 0},
		{"group", current, "completed", 0},
		{"changed_revision", current, "completed", 0},
		{"local", current, "completed", 0},
		{"missing_status", current, "", 0},
		{"reattached", current, "completed", 0},
		{"partial", current, "completed", 0},
		{"ambiguous", current, "completed", 0},
		{"failed", current, "failed", 0},
		{"interrupted", current, "interrupted", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := "feishu:app-1:user:ou_test"
			if tc.name == "group" {
				sid = "feishu:app-1:chat:oc_dm"
			}
			g := &finalDeliveryGateway{}
			a, _ := finalDeliveryTestApp(t, g)
			svc := a.service
			root := evalSymlinkForTest(t, t.TempDir())
			svc.MaterializeSurfaceResume(sid, "app-1", "oc_dm", "ou_test", state.ProductModeNormal, agentproto.BackendCodex, "", state.SurfaceVerbosityNormal, "")
			svc.UpsertInstance(&state.InstanceRecord{InstanceID: "inst", Online: true, Managed: true, Source: "headless", Backend: agentproto.BackendCodex, WorkspaceRoot: root, Threads: map[string]*state.ThreadRecord{"th": {ThreadID: "th", Loaded: true, CWD: root}}})
			tr := codex.NewTranslator("inst")
			observe := func(raw string) codex.Result {
				r, err := tr.ObserveServer([]byte(raw))
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			observe(`{"method":"thread/started","params":{"thread":{"id":"th"}}}`)
			for _, kind := range []control.ActionKind{control.ActionAttachInstance, control.ActionUseThread, control.ActionTextMessage} {
				events := svc.ApplySurfaceAction(control.Action{Kind: kind, SurfaceSessionID: sid, GatewayID: "app-1", ChatID: "oc_dm", ActorUserID: "ou_test", MessageID: "om_source", InstanceID: "inst", ThreadID: "th", Text: "test"})
				for _, ev := range events {
					if ev.Command != nil && ev.Command.Kind == agentproto.CommandPromptSend {
						if tc.name == "local" {
							continue
						}
						if _, err := tr.TranslateCommand(*ev.Command); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			var finals []eventcontract.Event
			feed := func(raw string) {
				for _, native := range observe(raw).Events {
					for _, ev := range svc.ApplyAgentEvent("inst", native) {
						if ev.Block != nil && ev.Block.Final {
							finals = append(finals, ev)
						}
					}
				}
			}
			feed(`{"method":"turn/started","params":{"threadId":"th","turn":{"id":"turn-1","status":"inProgress"}}}`)
			feed(`{"method":"item/completed","params":{"threadId":"th","turnId":"turn-1","item":{"id":"msg","type":"agentMessage","phase":"final_answer","text":"answer"}}}`)
			const changed = `{"method":"thread/readState/changed","params":{"threadId":"th","readState":%s}}`
			if tc.snapshot != "" {
				feed(fmt.Sprintf(changed, tc.snapshot))
			}
			feed(fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"th","turn":{"id":"turn-1","status":%q}}}`, tc.status))
			if tc.status == "completed" && len(finals) != 1 {
				t.Fatalf("got %d final blocks", len(finals))
			}
			var frames [][]byte
			a.sendAgentCommand = func(id string, cmd agentproto.Command) error {
				if id != "inst" || cmd.Target.ThreadID != "th" || cmd.Target.TurnID != "turn-1" || cmd.Origin.Surface != sid {
					t.Fatal("wrong target")
				}
				if !pendingFinalForTest(t, a).complete() {
					t.Fatal("marked read before last receipt")
				}
				for range 2 {
					out, err := tr.TranslateCommand(cmd)
					if err != nil {
						t.Fatal(err)
					}
					frames = append(frames, out...)
				}
				return nil
			}
			switch tc.name {
			case "manual_during_send":
				g.hook = func() { observe(fmt.Sprintf(changed, manual)) }
			case "changed_revision":
				g.hook = func() { observe(fmt.Sprintf(changed, strings.ReplaceAll(current, "rev-1", "rev-2"))) }
			case "restarted":
				g.hook = func() { tr.PrepareChildRestartRestorePolicy(nil) }
			case "recalled_during_send":
				a.gateway = recalledReadGateway{g}
			case "next_turn":
				g.hook = func() { observe(`{"method":"turn/started","params":{"threadId":"th","turn":{"id":"new"}}}`) }
			case "reattached":
				g.hook = func() { svc.Surface(sid).AttachedInstanceID = "other" }
			case "partial":
				g.failAt = 2
			case "ambiguous":
				g.noID = true
			}
			for _, ev := range finals {
				if tc.name == "partial" || tc.name == "delivered" {
					ev.Block.Text = strings.Repeat("A long final answer paragraph.\n", 3000)
				}
				err := a.deliverUIEvent(ev)
				if tc.name == "partial" || tc.name == "ambiguous" {
					if err == nil {
						t.Fatal("expected delivery failure")
					}
					if err := retryFinalForTest(t, a, pendingFinalForTest(t, a).ID); tc.name == "partial" && err != nil {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if len(frames) != tc.want {
				t.Fatalf("got %d read updates, want %d", len(frames), tc.want)
			}
			if tc.want == 0 {
				return
			}
			if len(g.accepted) < 2 {
				t.Fatal("did not exercise multipart delivery")
			}
			var req struct {
				ID, Method string
				Params     struct {
					ThreadID, ExpectedRevision string
					Operation                  struct{ Type string }
				}
			}
			if json.Unmarshal(frames[0], &req) != nil || req.ID == "" || req.Method != "thread/readState/update" || req.Params.ThreadID != "th" || req.Params.ExpectedRevision != "rev-1" || req.Params.Operation.Type != "read" {
				t.Fatalf("invalid update %s", frames[0])
			}
			conflict := observe(fmt.Sprintf(`{"id":%q,"error":{"code":-32001,"message":"revision conflict"}}`, req.ID))
			if !conflict.Suppress || len(conflict.Events)+len(conflict.OutboundToCodex) != 0 {
				t.Fatal("conflict must be private and never retried")
			}
		})
	}
}
