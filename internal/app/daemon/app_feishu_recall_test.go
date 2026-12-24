package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

type recallGateway struct {
	recordingGateway
	known   map[string]bool
	check   func(string) bool
	onAdd   func(feishu.Operation)
	queries []string
}

func (g *recallGateway) Apply(ctx context.Context, ops []feishu.Operation) error {
	for _, op := range ops {
		if op.Kind == feishu.OperationAddReaction && g.onAdd != nil {
			g.onAdd(op)
		}
	}
	return g.recordingGateway.Apply(ctx, ops)
}

func (g *recallGateway) MessageRecalled(ctx context.Context, bot, id string, verify bool) bool {
	if bot != "app-1" {
		panic("wrong gateway")
	}
	if verify {
		g.queries = append(g.queries, id)
		if g.check != nil && g.check(id) {
			g.known[id] = true
		}
	}
	return g.known[id]
}

const recallSurface = "feishu:app-1:chat:oc_test"

func recallTestApp(t *testing.T) (*App, *recallGateway, *[]agentproto.Command) {
	t.Helper()
	g := &recallGateway{known: map[string]bool{}}
	a := New(":0", ":0", g, agentproto.ServerIdentity{})
	root := evalSymlinkForTest(t, t.TempDir())
	a.service.UpsertInstance(&state.InstanceRecord{InstanceID: "inst-1", DisplayName: "test", WorkspaceRoot: root, WorkspaceKey: root, Online: true, ObservedFocusedThreadID: "thread-1", Threads: map[string]*state.ThreadRecord{"thread-1": {ThreadID: "thread-1", Name: "test", CWD: root, Loaded: true}}})
	a.HandleAction(context.Background(), control.Action{Kind: control.ActionAttachInstance, SurfaceSessionID: recallSurface, GatewayID: "app-1", ChatID: "oc_test", ActorUserID: "user", InstanceID: "inst-1"})
	a.HandleAction(context.Background(), control.Action{Kind: control.ActionUseThread, SurfaceSessionID: recallSurface, GatewayID: "app-1", ChatID: "oc_test", ActorUserID: "user", ThreadID: "thread-1"})
	commands := []agentproto.Command{}
	a.sendAgentCommand = func(_ string, c agentproto.Command) error { commands = append(commands, c); return nil }
	return a, g, &commands
}

func recallText(a *App, id string) {
	a.HandleAction(context.Background(), control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: recallSurface, GatewayID: "app-1", ChatID: "oc_test", ActorUserID: "user", MessageID: id, Text: "same text"})
}

func TestThreadRefreshKeepsPendingPrompt(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		afterSend, failRefresh bool
	}{
		{"during_typing", false, false},
		{"after_send", true, false},
		{"failed_during_typing", false, true},
		{"failed_after_send", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, g, sent := recallTestApp(t)
			ctx := context.Background()
			send := a.sendAgentCommand
			a.sendAgentCommand = func(id string, cmd agentproto.Command) error {
				err := send(id, cmd)
				if tc.failRefresh && cmd.Kind == agentproto.CommandThreadsRefresh {
					return fmt.Errorf("refresh unavailable")
				}
				return err
			}
			refresh := func() {
				a.handleUIEvents(ctx, []eventcontract.Event{{
					Kind: eventcontract.KindAgentCommand, SurfaceSessionID: recallSurface,
					Command: &agentproto.Command{Kind: agentproto.CommandThreadsRefresh, Origin: agentproto.Origin{Surface: recallSurface}},
				}})
			}
			// The daemon releases its lock while adding the typing
			// reaction. A startup refresh can arrive before the prompt is sent.
			g.onAdd = func(op feishu.Operation) {
				if !tc.afterSend && op.MessageID == "om_first" && op.EmojiType == "THINKING" {
					refresh()
				}
			}
			recallText(a, "om_first")
			if tc.afterSend {
				refresh()
			}
			if len(*sent) != 2 {
				t.Fatalf("expected one refresh and one prompt, got %d commands", len(*sent))
			}
			prompt, list := (*sent)[0], (*sent)[1]
			if !tc.afterSend {
				prompt, list = list, prompt
			}
			if list.Kind != agentproto.CommandThreadsRefresh || prompt.Kind != agentproto.CommandPromptSend ||
				prompt.Origin.MessageID != "om_first" || prompt.Target.ThreadID != "thread-1" || prompt.CommandID == list.CommandID {
				t.Fatalf("unexpected commands: %s and %s for %s", list.Kind, prompt.Kind, prompt.Origin.MessageID)
			}
			if !tc.failRefresh {
				a.onCommandAck(ctx, "inst-1", agentproto.CommandAck{CommandID: list.CommandID, Accepted: true})
			}
			pending := a.service.PendingRemoteTurns()
			if len(pending) != 1 || pending[0].CommandID != prompt.CommandID || pending[0].SourceMessageID != "om_first" {
				t.Fatalf("refresh took ownership of the prompt: %+v", pending)
			}
			recallText(a, "om_next")
			if len(*sent) != 2 {
				t.Fatal("next message bypassed the pending prompt")
			}
			origin := agentproto.Initiator{Kind: agentproto.InitiatorRemoteSurface, SurfaceSessionID: recallSurface}
			a.onEvents(ctx, "inst-1", []agentproto.Event{
				{Kind: agentproto.EventTurnStarted, ThreadID: "thread-1", TurnID: "turn-1", Initiator: origin},
				{Kind: agentproto.EventTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Initiator: origin, Status: "completed"},
			})
			if len(*sent) != 3 || (*sent)[2].Kind != agentproto.CommandPromptSend || (*sent)[2].Origin.MessageID != "om_next" {
				t.Fatal("queued follow-up did not dispatch exactly once")
			}
		})
	}
}

func TestRecallBeforePromptDoesNotSendOrBlockNext(t *testing.T) {
	for _, emoji := range []string{"OneSecond", "THINKING"} {
		t.Run(emoji, func(t *testing.T) {
			a, g, sent := recallTestApp(t)
			g.onAdd = func(op feishu.Operation) {
				if op.EmojiType == emoji && op.MessageID == "om_old" {
					g.known[op.MessageID] = true
				}
			}
			recallText(a, "om_old")
			if len(*sent) != 0 || len(a.service.PendingRemoteTurns()) != 0 || a.service.Surface(recallSurface).ActiveQueueItemID != "" {
				t.Fatal("withdrawn input dispatched or left ownership behind")
			}
			recallText(a, "om_new")
			if len(*sent) != 1 || (*sent)[0].Origin.MessageID != "om_new" || len(g.queries) > 0 {
				t.Fatalf("resend changed, sent=%d queries=%v", len(*sent), g.queries)
			}
		})
	}
}

func TestRecallWaitedQueueChecksOnceAndAdvances(t *testing.T) {
	a, g, sent := recallTestApp(t)
	a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventLocalInteractionObserved, ThreadID: "thread-1", Action: "turn_start"}})
	recallText(a, "om_old")
	recallText(a, "om_new")
	if len(*sent) != 0 || len(g.queries) != 0 {
		t.Fatal("checked before queue became eligible")
	}
	g.check = func(id string) bool {
		if !a.mu.TryLock() {
			t.Error("remote query held daemon lock")
			return false
		}
		a.mu.Unlock()
		return id == "om_old"
	}
	a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Status: "completed", Initiator: agentproto.Initiator{Kind: agentproto.InitiatorLocalUI}}})
	a.onTick(context.Background(), time.Now().Add(2*time.Second))
	if len(*sent) != 1 || (*sent)[0].Origin.MessageID != "om_new" || fmt.Sprint(g.queries) != "[om_old om_new]" {
		t.Fatalf("sent=%d queries=%v", len(*sent), g.queries)
	}
	for _, op := range g.operations {
		if op.MessageID == "om_old" && op.EmojiType == "THINKING" && op.Kind == feishu.OperationAddReaction {
			t.Fatal("withdrawn input shown as started")
		}
	}
}

type withdrawnFinalGateway struct {
	*finalDeliveryGateway
	attemptsMade int
	fail         error
}

func (g *withdrawnFinalGateway) Apply(ctx context.Context, ops []feishu.Operation) error {
	g.attemptsMade++
	return g.fail
}
func TestRecallFinalReplyStopsPersistently(t *testing.T) {
	for _, tc := range []struct {
		api  string
		code int
		stop bool
	}{{"im.v1.message.reply", 230011, true}, {"im.v1.message.create", 230011, false}, {"im.v1.message.reply", 230099, false}} {
		t.Run(fmt.Sprint(tc.api, tc.code), func(t *testing.T) {
			g := &withdrawnFinalGateway{finalDeliveryGateway: &finalDeliveryGateway{}, fail: fmt.Errorf("wrapped: %w", &feishu.APIError{API: tc.api, Code: tc.code, Msg: "The message was withdrawn."})}
			a, e := finalDeliveryTestApp(t, g.finalDeliveryGateway)
			a.gateway = g
			err := a.deliverUIEvent(e)
			rec := pendingFinalForTest(t, a)
			if !tc.stop {
				if err == nil || rec.Stopped != "" {
					t.Fatal("unrelated failure became permanent")
				}
				return
			}
			if err != nil || rec.Stopped != "reply_target_recalled" || rec.complete() {
				t.Fatalf("err=%v stopped=%q complete=%v", err, rec.Stopped, rec.complete())
			}
			b, _ := finalDeliveryTestApp(t, g.finalDeliveryGateway)
			b.gateway = g
			b.headlessRuntime.Paths.StateDir = a.headlessRuntime.Paths.StateDir
			b.service.Surface(e.SurfaceSessionID).ClaimedWorkspaceKey = a.service.Surface(e.SurfaceSessionID).ClaimedWorkspaceKey
			if err := b.deliverUIEvent(e); err != nil {
				t.Fatal(err)
			}
			if g.attemptsMade != 1 {
				t.Fatalf("retried withdrawn reply %d times", g.attemptsMade)
			}
		})
	}
}

func TestRecallQueuedReactionClearsImmediatelyAndProtectsRunning(t *testing.T) {
	a, g, sent := recallTestApp(t)
	recallText(a, "om_running")
	a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventTurnStarted, ThreadID: "thread-1", TurnID: "turn-1", Initiator: agentproto.Initiator{Kind: agentproto.InitiatorUnknown}}})
	g.onAdd = func(op feishu.Operation) {
		if op.EmojiType == "OneSecond" {
			g.known[op.MessageID] = true
		}
	}
	recallText(a, "om_old")
	a.HandleAction(context.Background(), control.Action{Kind: control.ActionMessageRecalled, SurfaceSessionID: recallSurface, GatewayID: "app-1", ActorUserID: "user", ChatID: "oc_test", TargetMessageID: "om_running"})
	if len(*sent) != 1 || len(a.service.ActiveRemoteTurns()) != 1 || len(a.service.Surface(recallSurface).QueuedQueueItemIDs) != 0 {
		t.Fatal("started task interrupted or withdrawn item left queued")
	}
}

func TestRecallSteerAllFiltersOnlyWithdrawnInputs(t *testing.T) {
	for _, all := range []bool{true, false} {
		t.Run(fmt.Sprint(all), func(t *testing.T) {
			a, g, sent := recallTestApp(t)
			recallText(a, "om_running")
			a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventTurnStarted, ThreadID: "thread-1", TurnID: "turn-1", Initiator: agentproto.Initiator{Kind: agentproto.InitiatorUnknown}}})
			recallText(a, "om_old")
			recallText(a, "om_new")
			g.check = func(id string) bool { return all || id == "om_old" }
			a.HandleAction(context.Background(), control.Action{Kind: control.ActionSteerAll, SurfaceSessionID: recallSurface, GatewayID: "app-1", ActorUserID: "user", ChatID: "oc_test"})
			if len(a.service.ActiveRemoteTurns()) != 1 || fmt.Sprint(g.queries) != "[om_old om_new]" {
				t.Fatalf("active turn changed or wrong queries %v", g.queries)
			}
			if all {
				if len(*sent) != 1 {
					t.Fatal("empty steer sent")
				}
			} else {
				if len(*sent) != 2 || (*sent)[1].Kind != agentproto.CommandTurnSteer || (*sent)[1].Origin.MessageID != "om_new" || len((*sent)[1].Prompt.Inputs) != 1 {
					t.Fatal("surviving steer lost or contaminated")
				}
				a.onCommandAck(context.Background(), "inst-1", agentproto.CommandAck{CommandID: (*sent)[1].CommandID, Accepted: true})
				var thumbs []string
				for _, op := range g.operations {
					if op.Kind == feishu.OperationAddReaction && op.EmojiType == "THUMBSUP" {
						thumbs = append(thumbs, op.MessageID)
					}
				}
				if fmt.Sprint(thumbs) != "[om_new]" {
					t.Fatalf("incorrect steer acknowledgement: %v", thumbs)
				}
			}
		})
	}
}

func TestRecallDuringLookupDoesNotSendStaleCommand(t *testing.T) {
	a, g, sent := recallTestApp(t)
	a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventLocalInteractionObserved, ThreadID: "thread-1", Action: "turn_start"}})
	recallText(a, "om_old")
	recallText(a, "om_next")
	g.check = func(id string) bool {
		if id == "om_old" {
			a.HandleAction(context.Background(), control.Action{Kind: control.ActionMessageRecalled, SurfaceSessionID: recallSurface, GatewayID: "app-1", ActorUserID: "user", ChatID: "oc_test", TargetMessageID: id})
		}
		return false
	}
	a.onEvents(context.Background(), "inst-1", []agentproto.Event{{Kind: agentproto.EventTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Status: "completed", Initiator: agentproto.Initiator{Kind: agentproto.InitiatorLocalUI}}})
	a.onTick(context.Background(), time.Now().Add(2*time.Second))
	if len(*sent) != 1 || (*sent)[0].Origin.MessageID != "om_next" {
		t.Fatal("stale command sent or successor lost")
	}
}
