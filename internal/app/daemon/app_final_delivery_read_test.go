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
		{"queued_before_completion", current, "completed", 1},
		{"queued_before_receipt", current, "completed", 1},
		{"same_chat_running", current, "completed", 1},
		{"same_chat_new_result", current, "completed", 0},
		{"same_chat_manual", current, "completed", 0},
		{"same_chat_wrong_surface", current, "completed", 0},
		{"wrong_thread_snapshot", "", "completed", 0},
		{"changed_twice_before_completion", current, "completed", 0},
		{"duplicate_notification", current, "completed", 1},
		{"missing_then_new_revision", `{"firstUnread":{"type":"turn","turnId":"turn-1"}}`, "completed", 0},
		{"queue_backlog", current, "completed", 1},
		{"three_subagents", current, "completed", 1},
		{"reused_subagent", current, "completed", 1},
		{"child_during_delivery", current, "completed", 1},
		{"subagent_with_older", `{"firstUnread":{"type":"turn","turnId":"older"},"revision":"rev-1"}`, "completed", 0},
		{"subagent_with_manual", current, "completed", 0},
		{"subagent_with_next_turn", current, "completed", 0},
		{"subagent_wrong_root", current, "completed", 1},
		{"subagent_missing_root", current, "completed", 1},
		{"subagent_wrong_parent_turn", current, "completed", 1},
		{"subagent_wrong_completion", current, "completed", 1},
		{"subagent_without_start", current, "completed", 1},
		{"subagent_local_input", current, "completed", 0},
		{"subagent_without_main_receipt", current, "completed", 0},
		{"unannounced_thread", current, "completed", 1},
		{"unrelated_read_change", current, "completed", 1},
		{"unrelated_completion", current, "completed", 1},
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
			// A real second input, not a synthetic busy flag. Dispatch is normally
			// emitted before the first answer is ACKed, but sent afterwards.
			var followUp *agentproto.Command
			capture := func(ev eventcontract.Event) {
				if ev.Command != nil && ev.Command.Kind == agentproto.CommandPromptSend && ev.Command.Origin.MessageID == "om_next" {
					followUp = ev.Command
				}
			}
			enqueue := func() {
				for _, ev := range svc.ApplySurfaceAction(control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: sid, GatewayID: "app-1", ChatID: "oc_dm", ActorUserID: "ou_test", MessageID: "om_next", Text: "follow-up"}) {
					capture(ev)
				}
			}
			var finals []eventcontract.Event
			feed := func(raw string) {
				for _, native := range observe(raw).Events {
					for _, ev := range svc.ApplyAgentEvent("inst", native) {
						capture(ev)
						if ev.Block != nil && ev.Block.Final {
							finals = append(finals, ev)
						}
					}
				}
			}
			feed(`{"method":"turn/started","params":{"threadId":"th","turn":{"id":"turn-1","rootTurnId":"turn-1","status":"inProgress"}}}`)
			switch tc.name {
			case "queued_before_completion", "queue_backlog":
				// 2026-12-29: enqueue B while A is still running.
				enqueue()
				if len(svc.Surface(sid).QueuedQueueItemIDs) != 1 || followUp != nil {
					t.Fatal("B did not queue behind A")
				}
			case "three_subagents", "subagent_with_older", "subagent_with_manual", "subagent_with_next_turn", "subagent_without_main_receipt":
				replayParallelSubagents(feed)
			case "subagent_local_input":
				announceSubagent(feed, "turn-1", "a", "started")
				if _, err := tr.ObserveClient([]byte(`{"id":"local","method":"turn/start","params":{"threadId":"a"}}`)); err != nil {
					t.Fatal(err)
				}
				feed(childTurn("started", "a", "turn-1"))
				if _, err := tr.ObserveClient([]byte(`{"id":"back","method":"thread/resume","params":{"threadId":"th"}}`)); err != nil {
					t.Fatal(err)
				}
			case "subagent_wrong_completion":
				announceSubagent(feed, "turn-1", "a", "started")
				feed(childTurn("started", "a", "turn-1"))
				feed(strings.Replace(childTurn("completed", "a", "turn-1"), "worker-a", "other", 1))
			case "subagent_without_start":
				announceSubagent(feed, "turn-1", "a", "started")
				feed(childTurn("completed", "a", "turn-1"))
			case "reused_subagent", "child_during_delivery":
				announceSubagent(feed, "turn-1", "a", "interacted")
				feed(childTurn("started", "a", "turn-1"))
				if tc.name == "reused_subagent" {
					feed(childTurn("completed", "a", "turn-1"))
				}
			case "subagent_wrong_root", "subagent_missing_root":
				announceSubagent(feed, "turn-1", "a", "started")
				rootID := "another"
				if tc.name == "subagent_missing_root" {
					rootID = ""
				}
				feed(childTurn("started", "a", rootID))
			case "subagent_wrong_parent_turn":
				announceSubagent(feed, "old", "a", "started")
				feed(childTurn("started", "a", "turn-1"))
			case "unannounced_thread":
				feed(childTurn("started", "a", "turn-1"))
			case "unrelated_completion":
				feed(childTurn("completed", "a", "turn-1"))
			}
			feed(`{"method":"item/completed","params":{"threadId":"th","turnId":"turn-1","item":{"id":"msg","type":"agentMessage","phase":"final_answer","text":"answer"}}}`)
			const changed = `{"method":"thread/readState/changed","params":{"threadId":"th","readState":%s}}`
			if tc.snapshot != "" {
				feed(fmt.Sprintf(changed, tc.snapshot))
			}
			if tc.name == "wrong_thread_snapshot" {
				feed(strings.Replace(fmt.Sprintf(changed, current), `"th"`, `"other"`, 1))
			}
			if tc.name == "duplicate_notification" || tc.name == "missing_then_new_revision" {
				feed(fmt.Sprintf(changed, current))
			}
			if tc.name == "changed_twice_before_completion" {
				feed(fmt.Sprintf(changed, manual))
				feed(fmt.Sprintf(changed, strings.Replace(current, "rev-1", "rev-3", 1)))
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
			case "duplicate_notification":
				g.hook = func() { observe(fmt.Sprintf(changed, current)) }
			case "queue_backlog":
				g.hook = func() {
					svc.ApplySurfaceAction(control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: sid, GatewayID: "app-1", ChatID: "oc_dm", ActorUserID: "ou_test", MessageID: "om_third", Text: "one more"})
					if len(svc.Surface(sid).QueuedQueueItemIDs) != 1 {
						t.Fatal("no pending input behind B")
					}
				}
			case "queued_before_receipt":
				// 2026-12-29: A already completed; B arrives during the HTTP send.
				g.hook = enqueue
			case "same_chat_running", "same_chat_new_result", "same_chat_manual", "same_chat_wrong_surface":
				g.hook = func() {
					enqueue()
					if followUp == nil {
						t.Fatal("no follow-up dispatch")
					}
					prompt := *followUp
					if tc.name == "same_chat_wrong_surface" {
						prompt.Origin.Surface = "feishu:app-2:user:ou_test"
					}
					if _, err := tr.TranslateCommand(prompt); err != nil {
						t.Fatal(err)
					}
					feed(`{"method":"turn/started","params":{"threadId":"th","turn":{"id":"turn-2","status":"inProgress"}}}`)
					if svc.Instance("inst").ActiveTurnID != "turn-2" {
						t.Fatal("B did not start")
					}
					if tc.name == "same_chat_new_result" {
						// B was published. The first unread position still says A.
						observe(fmt.Sprintf(changed, strings.Replace(current, "rev-1", "rev-2", 1)))
					}
					if tc.name == "same_chat_manual" {
						observe(fmt.Sprintf(changed, manual))
					}
				}
			case "child_during_delivery":
				g.hook = func() {
					observe(`{"method":"thread/readState/changed","params":{"threadId":"a","readState":{"firstUnread":null,"revision":"child-rev"}}}`)
					observe(childTurn("completed", "a", "turn-1"))
				}
			case "unrelated_read_change":
				g.hook = func() {
					observe(`{"method":"thread/readState/changed","params":{"threadId":"other","readState":{"firstUnread":null,"revision":"rev-2"}}}`)
				}
			case "manual_during_send", "subagent_with_manual":
				g.hook = func() { observe(fmt.Sprintf(changed, manual)) }
			case "changed_revision":
				g.hook = func() { observe(fmt.Sprintf(changed, strings.ReplaceAll(current, "rev-1", "rev-2"))) }
			case "restarted":
				g.hook = func() { tr.PrepareChildRestartRestorePolicy(nil) }
			case "recalled_during_send":
				a.gateway = recalledReadGateway{g}
			case "next_turn", "subagent_with_next_turn":
				g.hook = func() { observe(`{"method":"turn/started","params":{"threadId":"th","turn":{"id":"new"}}}`) }
			case "reattached":
				g.hook = func() { svc.Surface(sid).AttachedInstanceID = "other" }
			case "partial":
				g.failAt = 2
			case "ambiguous", "subagent_without_main_receipt":
				g.noID = true
			}
			for _, ev := range finals {
				if tc.name == "partial" || tc.name == "delivered" {
					ev.Block.Text = strings.Repeat("A long final answer paragraph.\n", 3000)
				}
				err := a.deliverUIEvent(ev)
				if tc.name == "partial" || tc.name == "ambiguous" || tc.name == "subagent_without_main_receipt" {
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
			if strings.HasPrefix(tc.name, "queued_before_") {
				s := svc.Surface(sid)
				next := s.QueueItems[s.ActiveQueueItemID]
				if followUp == nil || next == nil || next.SourceMessageID != "om_next" || next.Status != state.QueueItemDispatching {
					t.Fatalf("B must still be dispatching, command=%v item=%+v", followUp != nil, next)
				}
			}
			if len(frames) != tc.want {
				t.Fatalf("got %d read updates, want %d", len(frames), tc.want)
			}
			if tc.want == 0 {
				return
			}
			if tc.name == "delivered" && len(g.accepted) < 2 {
				t.Fatal("did not exercise multipart delivery")
			}
			if tc.name == "three_subagents" && len(g.accepted) != 1 {
				t.Fatalf("expected one final message, got %d", len(g.accepted))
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

// Reduced from the 2026-12-29 trace. One remote turn announced A, B, C
// separately. They finished C, A, B before the parent's unread notification.
// Keep distinct thread and turn IDs and send all events through the service.
func replayParallelSubagents(feed func(string)) {
	for _, child := range []string{"a", "b", "c"} {
		announceSubagent(feed, "turn-1", child, "started")
		feed(childTurn("started", child, "turn-1"))
	}
	for _, child := range []string{"c", "a", "b"} {
		announceSubagent(feed, "turn-1", child, "completed")
		feed(childTurn("completed", child, "turn-1"))
	}
}

func announceSubagent(feed func(string), parentTurn, child, kind string) {
	for _, phase := range []string{"started", "completed"} {
		feed(fmt.Sprintf(`{"method":"item/%s","params":{"threadId":"th","turnId":%q,"item":{"id":"activity-%s-%s","type":"subAgentActivity","kind":%q,"agentThreadId":%q}}}`, phase, parentTurn, child, kind, kind, child))
	}
}

func childTurn(phase, child, root string) string {
	status := "inProgress"
	if phase == "completed" {
		status = "completed"
	}
	return fmt.Sprintf(`{"method":"turn/%s","params":{"threadId":%q,"turn":{"id":"worker-%s","rootTurnId":%q,"status":%q,"error":null}}}`, phase, child, child, root, status)
}
