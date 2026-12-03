package orchestrator

import (
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func catchUpPickerFixture(t *testing.T, online bool) (*Service, string, string) {
	t.Helper()
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	svc := newServiceForTest(&now)
	cwd := t.TempDir()
	svc.UpsertInstance(&state.InstanceRecord{InstanceID: "instance", WorkspaceRoot: cwd, WorkspaceKey: cwd, Online: online,
		Source: "headless", Managed: true, CapabilitiesDeclared: true,
		Capabilities: agentproto.Capabilities{ThreadPrediction: true, ThreadPredictionCatchUp: true},
		Threads:      map[string]*state.ThreadRecord{"thread-1": {ThreadID: "thread-1", CWD: cwd, Loaded: true, LastUsedAt: now}}})
	view := singleTargetPickerEvent(t, svc.ApplySurfaceAction(control.Action{Kind: control.ActionListInstances,
		SurfaceSessionID: "surface-1", ChatID: "chat-1", ActorUserID: "user-1"}))
	return svc, view.PickerID, cwd
}

func catchUpConfirmPicker(svc *Service, pickerID, cwd string) []eventcontract.Event {
	return svc.ApplySurfaceAction(control.Action{Kind: control.ActionTargetPickerConfirm, SurfaceSessionID: "surface-1",
		ActorUserID: "user-1", PickerID: pickerID, WorkspaceKey: cwd, TargetPickerValue: targetPickerThreadValue("thread-1")})
}

func catchUpConnectPickerInstance(t *testing.T, svc *Service, cwd string) []eventcontract.Event {
	t.Helper()
	pending := svc.root.Surfaces["surface-1"].PendingHeadless
	if pending == nil {
		t.Fatal("picker must start an existing-thread managed restore")
	}
	svc.UpsertInstance(&state.InstanceRecord{InstanceID: pending.InstanceID, WorkspaceRoot: cwd, WorkspaceKey: cwd,
		Source: "headless", Managed: true, Online: true, CapabilitiesDeclared: true,
		Capabilities: agentproto.Capabilities{ThreadPrediction: true, ThreadPredictionCatchUp: true}, Threads: map[string]*state.ThreadRecord{}})
	return svc.ApplyInstanceConnected(pending.InstanceID)
}

func TestPredictionCatchUpActualPickerConfirmsExistingThread(t *testing.T) {
	for _, online := range []bool{true, false} {
		t.Run(map[bool]string{true: "immediate", false: "managed"}[online], func(t *testing.T) {
			svc, pickerID, cwd := catchUpPickerFixture(t, online)
			events := catchUpConfirmPicker(svc, pickerID, cwd)
			if !online {
				if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
					t.Fatal("picker cannot sample before managed restore")
				}
				events = catchUpConnectPickerInstance(t, svc, cwd)
			}
			request := requireCatchUpRequest(t, events)
			if request.Origin.UserID != "user-1" || request.Target.ThreadID != "thread-1" {
				t.Fatal("picker catch_up must freeze the confirming user and selected thread")
			}
		})
	}
}

func TestPredictionCatchUpPickerKeepsPendingTextPriority(t *testing.T) {
	for _, online := range []bool{true, false} {
		t.Run(map[bool]string{true: "immediate", false: "managed"}[online], func(t *testing.T) {
			svc, pickerID, cwd := catchUpPickerFixture(t, online)
			svc.root.Surfaces["surface-1"].PendingTextInput = &state.PendingTextInputRecord{
				SourceMessageID: "pending-message", ActorUserID: "user-1", Text: "先处理这条请求"}
			events := catchUpConfirmPicker(svc, pickerID, cwd)
			if !online {
				events = append(events, catchUpConnectPickerInstance(t, svc, cwd)...)
			}
			if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
				t.Fatal("picker catch_up cannot compete with pending text replay")
			}
		})
	}
}

func TestPredictionCatchUpPickerFailedSelectionDoesNotArm(t *testing.T) {
	svc, pickerID, cwd := catchUpPickerFixture(t, true)
	delete(svc.root.Instances["instance"].Threads, "thread-1")
	if findAgentCommand(catchUpConfirmPicker(svc, pickerID, cwd), agentproto.CommandThreadPredictionRequest) != nil {
		t.Fatal("failed picker confirmation cannot arm catch_up")
	}
}

func TestPredictionCatchUpPickerNewThreadDoesNotArm(t *testing.T) {
	svc, pickerID, cwd := catchUpPickerFixture(t, true)
	events := svc.ApplySurfaceAction(control.Action{Kind: control.ActionTargetPickerConfirm, SurfaceSessionID: "surface-1",
		ActorUserID: "user-1", PickerID: pickerID, WorkspaceKey: cwd, TargetPickerValue: targetPickerNewThreadValue})
	if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
		t.Fatal("new-thread picker selection must not request catch_up")
	}
	surface := svc.root.Surfaces["surface-1"]
	if surface.RouteMode != state.RouteModeNewThreadReady && (surface.PendingHeadless == nil || !surface.PendingHeadless.PrepareNewThread) {
		t.Fatal("fixture must actually accept the new-thread selection")
	}
}

func TestPredictionCatchUpRejectsChangedCurrentActor(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	request := requireCatchUpRequest(t, catchUpPick(svc, sid, "thread-1"))
	svc.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, SurfaceSessionID: sid, ActorUserID: "other-user"})
	if findPageEvent(svc.ApplyAgentEvent(iid, predictionTestResult(t, request.CommandID, "past-turn", "其他用户当前不可见"))) != nil {
		t.Fatal("catch_up must recheck the frozen initiating actor before display")
	}
}

func TestPredictionCatchUpManagedRestoreRejectsChangedCurrentActor(t *testing.T) {
	svc, pickerID, cwd := catchUpPickerFixture(t, false)
	catchUpConfirmPicker(svc, pickerID, cwd)
	svc.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, SurfaceSessionID: "surface-1", ActorUserID: "other-user"})
	if findAgentCommand(catchUpConnectPickerInstance(t, svc, cwd), agentproto.CommandThreadPredictionRequest) != nil {
		t.Fatal("managed catch_up cannot switch its initiating actor")
	}
}

func TestPredictionCatchUpConfirmKickUsesExplicitSelection(t *testing.T) {
	svc, sid, _ := catchUpTestSetup(t)
	events := svc.ApplySurfaceAction(control.Action{Kind: control.ActionConfirmKickThread,
		SurfaceSessionID: sid, ActorUserID: "user-1", ThreadID: "thread-2"})
	requireCatchUpRequest(t, events)
}

func TestPredictionCatchUpConfirmedIdleTakeover(t *testing.T) {
	svc, sid, iid := catchUpTestSetup(t)
	victim := svc.ensureSurface(control.Action{SurfaceSessionID: "victim", ActorUserID: "previous-user"})
	victim.AttachedInstanceID, victim.SelectedThreadID = iid, "thread-2"
	svc.threadClaims["thread-2"] = &threadClaimRecord{InstanceID: iid, ThreadID: "thread-2", SurfaceSessionID: "victim"}
	events := svc.ApplySurfaceAction(control.Action{Kind: control.ActionConfirmKickThread,
		SurfaceSessionID: sid, ActorUserID: "user-1", ThreadID: "thread-2"})
	request := requireCatchUpRequest(t, events)
	if request.Origin.UserID != "user-1" || victim.SelectedThreadID != "" {
		t.Fatal("successful idle takeover must use the new explicit owner")
	}
}

func TestPredictionCatchUpActorlessSelectionNeverUsesPreviousActor(t *testing.T) {
	for _, kind := range []control.ActionKind{control.ActionUseThread, control.ActionConfirmKickThread} {
		t.Run(string(kind), func(t *testing.T) {
			svc, sid, _ := catchUpTestSetup(t)
			events := svc.ApplySurfaceAction(control.Action{Kind: kind, SurfaceSessionID: sid, ThreadID: "thread-2"})
			if svc.root.Surfaces[sid].SelectedThreadID != "thread-2" {
				t.Fatal("actorless selection must keep the existing route behavior")
			}
			if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
				t.Fatal("catch_up requires the actual confirming actor, not the previous surface user")
			}
		})
	}
	for _, online := range []bool{true, false} {
		t.Run(map[bool]string{true: "picker-immediate", false: "picker-managed"}[online], func(t *testing.T) {
			svc, pickerID, cwd := catchUpPickerFixture(t, online)
			events := svc.ApplySurfaceAction(control.Action{Kind: control.ActionTargetPickerConfirm, SurfaceSessionID: "surface-1",
				PickerID: pickerID, WorkspaceKey: cwd, TargetPickerValue: targetPickerThreadValue("thread-1")})
			if !online {
				events = append(events, catchUpConnectPickerInstance(t, svc, cwd)...)
			}
			if svc.root.Surfaces["surface-1"].SelectedThreadID != "thread-1" {
				t.Fatal("owner picker fallback must still select the existing thread")
			}
			if findAgentCommand(events, agentproto.CommandThreadPredictionRequest) != nil {
				t.Fatal("actorless picker confirmation must not arm catch_up")
			}
		})
	}
}
