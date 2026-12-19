package orchestrator

import (
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func catchUpTestSetup(t *testing.T) (*Service, string, string) {
	t.Helper()
	svc, sid, iid := predictionTestSetup(t)
	inst := svc.root.Instances[iid]
	inst.Capabilities.ThreadPredictionCatchUp = true
	other := *inst.Threads["thread-1"]
	other.ThreadID = "thread-2"
	inst.Threads[other.ThreadID] = &other
	return svc, sid, iid
}

func catchUpPick(svc *Service, sid, thread string) []eventcontract.Event {
	return svc.ApplySurfaceAction(control.Action{Kind: control.ActionUseThread, SurfaceSessionID: sid,
		ChatID: "chat-1", ActorUserID: "user-1", ThreadID: thread})
}

func requireCatchUpRequest(t *testing.T, events []eventcontract.Event) *agentproto.Command {
	t.Helper()
	request := findAgentCommand(events, agentproto.CommandThreadPredictionRequest)
	if request == nil || request.Prediction.GenerationTrigger != agentproto.PredictionTriggerCatchUp {
		var kinds []string
		for _, event := range events {
			kind := string(event.Kind)
			if event.Notice != nil {
				kind += ":" + event.Notice.Code
			}
			kinds = append(kinds, kind)
		}
		t.Fatalf("selection must request private catch_up preparation; events=%v", kinds)
	}
	if findAgentCommand(events, agentproto.CommandPromptSend) != nil {
		t.Fatal("selection must not send a user turn")
	}
	return request
}

func TestPredictionCatchUpSelectionBindsAuthoritativeResult(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	request := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if request.Target.ThreadID != "thread-1" || request.Prediction.SourceTurnID != "" {
		t.Fatalf("source must come from private native history, not catalog: %+v", request)
	}
	result := svc.ApplyAgentEvent(iid, predictionTestResult(t, request.CommandID, "persisted-turn", "继续检查实现"))
	if findPageEvent(result) == nil {
		t.Fatal("current authoritative catch_up result must show the existing suggestion page")
	}
	accepted := svc.ApplySurfaceAction(predictionTestAction(t, predictionAcceptKind, sid, request.CommandID, "user-1", ""))
	if findPageEvent(accepted) == nil || findAgentCommand(accepted, agentproto.CommandPromptSend) != nil {
		t.Fatal("adoption must remain an editable draft without automatically sending")
	}
}

func TestPredictionCatchUpMissingSourceNeverBecomesActionable(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	request := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, request.CommandID, "", "无来源建议"))) != nil {
		t.Fatal("a result without an authoritative turn cannot be shown")
	}
}

func TestPredictionCatchUpRejectsLateResultAfterReturningToSameThread(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	old := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if findAgentCommand(catchUpPick(svc, sid, "thread-2"), agentproto.CommandThreadPredictionCancel) == nil {
		t.Fatal("switching away must cancel the original preparation")
	}
	current := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if current.CommandID == old.CommandID {
		t.Fatal("returning to the same thread must use a fresh command identity")
	}
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, old.CommandID, "past-turn", "迟到 A"))) != nil {
		t.Fatal("A→B→A must not revive the first A request")
	}
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, current.CommandID, "current-turn", "当前 A"))) == nil {
		t.Fatal("current A result should still work")
	}
}

func TestPredictionCatchUpNewInputAndNativeActivityCancelPending(t *testing.T) {
	for _, cause := range []string{"text", "turn", "active", "disconnect"} {
		t.Run(cause, func(t *testing.T) {
			svc, sid, iid := catchUpTestSetup(t)
			request := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
			switch cause {
			case "text":
				svc.ApplySurfaceAction(control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: sid, ActorUserID: "user-1", Text: "我自己继续"})
			case "turn":
				svc.ApplyAgentEvent(iid, agentproto.Event{Kind: agentproto.EventTurnStarted, ThreadID: "thread-1", TurnID: "new-turn"})
			case "active":
				svc.ApplyAgentEvent(iid, agentproto.Event{Kind: agentproto.EventThreadRuntimeStatusUpdated, ThreadID: "thread-1", RuntimeStatus: &agentproto.ThreadRuntimeStatus{Type: agentproto.ThreadRuntimeStatusTypeActive}})
			case "disconnect":
				svc.ApplyInstanceDisconnected(iid)
			}
			if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, request.CommandID, "old-turn", "迟到建议"))) != nil {
				t.Fatal("canceled context cannot display a delayed catch_up result")
			}
		})
	}
}

func TestPredictionCatchUpDoesNotRepeatSameSourceAcrossSelections(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	first := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, first.CommandID, "same-source", "已展示"))) == nil {
		t.Fatal("first catch_up should display")
	}
	catchUpPick(svc, sid, "thread-2")
	again := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, again.CommandID, "same-source", "已展示"))) != nil {
		t.Fatal("repeated selection must not append the same source suggestion again")
	}
	newer := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, newer.CommandID, "new-source", "新一轮"))) == nil {
		t.Fatal("a genuinely newer source remains eligible")
	}
}

func TestPredictionCatchUpAllowsUnansweredAsyncQuestion(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	question := asyncPage(t, predictionCompleteTurn(t, svc, sid, iid, asyncQuestionEvent("question")))
	request := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	result := svc.ApplyAgentEvent(iid, predictionTestResult(t, request.CommandID, "turn-1", "继续检查"))
	if page := findPageEvent(result); page == nil || page.PageID != "prediction" {
		t.Fatal("unanswered async question blocked the catch-up result")
	}
	if !asyncPage(t, svc.ApplySurfaceAction(asyncAnswerAction(question, 0))).Sealed {
		t.Fatal("catch-up must leave the question answerable")
	}
}

func TestPredictionCatchUpRequiresNewCapabilityAndCleanInput(t *testing.T) {
	for _, blocker := range []string{"old-wrapper", "image", "file", "goal", "active", "queued", "pending-text"} {
		t.Run(blocker, func(t *testing.T) {
			svc, sid, iid := catchUpTestSetup(t)
			inst, surface := svc.root.Instances[iid], svc.root.Surfaces[sid]
			switch blocker {
			case "old-wrapper":
				inst.Capabilities.ThreadPredictionCatchUp = false
			case "image":
				surface.StagedImages = map[string]*state.StagedImageRecord{"image": {State: state.ImageStaged}}
			case "file":
				surface.StagedFiles = map[string]*state.StagedFileRecord{"file": {State: state.FileStaged}}
			case "goal":
				inst.Threads["thread-1"].ThreadGoal = &agentproto.ThreadGoalUpdate{Status: "active"}
			case "active":
				inst.ActiveTurnID = "active-turn"
			case "queued":
				surface.QueuedQueueItemIDs = []string{"queued-input"}
			case "pending-text":
				surface.PendingTextInput = &state.PendingTextInputRecord{Text: "待发送的正文"}
			}
			if findAgentCommand(catchUpPick(svc, sid, "thread-1"), agentproto.CommandThreadPredictionRequest) != nil {
				t.Fatal("catch_up cannot bypass capability or current input gates")
			}
		})
	}
}

func TestPredictionCatchUpPassiveEntryDoesNotRequest(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	for _, events := range [][]eventcontract.Event{
		svc.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, SurfaceSessionID: sid, ActorUserID: "user-1"}),
		svc.ApplyInstanceConnected(iid),
		svc.ApplyAgentEvent(iid, agentproto.Event{Kind: agentproto.EventThreadFocused, ThreadID: "thread-1"}),
	} {
		if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
			t.Fatal("status, reconnect and native focus must not create a selection intent")
		}
	}
}

func TestPredictionCatchUpWaitsForExplicitManagedThreadRestore(t *testing.T) {
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	svc := newServiceForTest(&now)
	svc.UpsertInstance(&state.InstanceRecord{InstanceID: "offline", WorkspaceRoot: "/tmp/catchup-workspace", WorkspaceKey: "/tmp/catchup-workspace",
		Threads: map[string]*state.ThreadRecord{"thread-1": {ThreadID: "thread-1", CWD: "/tmp/catchup-workspace", Loaded: true}}})
	initial := catchUpPick(svc, "surface-1", "thread-1")
	if findAgentCommand(initial, agentproto.CommandThreadPredictionRequest) != nil {
		t.Fatal("cannot sample before a managed wrapper is connected")
	}
	pending := svc.root.Surfaces["surface-1"].PendingHeadless
	if pending == nil {
		t.Fatalf("selection must start the existing managed restore; events=%d", len(initial))
	}
	svc.UpsertInstance(&state.InstanceRecord{InstanceID: pending.InstanceID, WorkspaceRoot: "/tmp/catchup-workspace", WorkspaceKey: "/tmp/catchup-workspace",
		Source: "headless", Managed: true, Online: true, CapabilitiesDeclared: true,
		Capabilities: agentproto.Capabilities{ThreadPrediction: true, ThreadPredictionCatchUp: true}, Threads: map[string]*state.ThreadRecord{}})
	request := requireCatchUpRequest(t, svc.ApplyInstanceConnected(pending.InstanceID))
	if request.Target.ThreadID != "thread-1" {
		t.Fatal("restored catch_up must stay bound to the explicitly selected thread")
	}
}
