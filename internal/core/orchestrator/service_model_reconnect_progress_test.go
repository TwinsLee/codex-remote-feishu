package orchestrator

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/codex"
	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func reconnectNoticeForTest(summary string) agentproto.Event {
	return agentproto.Event{
		Kind: agentproto.EventProtocolNotice, ThreadID: "thread-1", TurnID: "turn-1",
		ProtocolNotice: &agentproto.ProtocolNotice{
			Method: "error", Kind: "model_reconnect", ThreadID: "thread-1", TurnID: "turn-1", Summary: summary,
		},
	}
}

func TestCodexReconnectProgressReachesFeishuWithoutExecutionChanges(t *testing.T) {
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	svc := newServiceForTest(&now)
	surface := setupAutoWhipSurface(t, svc)
	surface.Verbosity = state.SurfaceVerbosityNormal
	startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续任务", "turn-1")
	svc.ApplySurfaceAction(control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: "surface-1", MessageID: "msg-2", Text: "后续任务"})
	executionState := func() []byte {
		b, err := json.Marshal([]any{surface.ActiveQueueItemID, surface.QueuedQueueItemIDs, surface.QueueItems, surface.DispatchMode, svc.activeRemoteBinding("inst-1", "turn-1")})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := executionState()
	translator := codex.NewTranslator("inst-1")
	projector := feishu.NewProjector()
	for _, attempt := range []string{"1/5", "2/5"} {
		observed, err := translator.ObserveServer([]byte(`{"method":"error","params":{"error":{"message":"Reconnecting... ` + attempt + `","additionalDetails":"private endpoint connection failed"},"willRetry":true,"threadId":"thread-1","turnId":"turn-1"}}`))
		if err != nil || len(observed.Events) != 1 {
			t.Fatalf("missing native retry notice: %#v, %v", observed, err)
		}
		events := svc.ApplyAgentEvent("inst-1", observed.Events[0])
		if len(events) != 1 || events[0].ExecCommandProgress == nil || events[0].SourceMessageID != "msg-1" {
			t.Fatalf("expected progress replying to original task: %#v", events)
		}
		if len(events[0].ExecCommandProgress.Timeline) != 1 {
			t.Fatalf("retries accumulated progress rows: %#v", events)
		}
		ops := projector.ProjectEvent("chat-1", events[0])
		if len(ops) != 1 || !strings.Contains(ops[0].CardBody, "正在重连") || !strings.Contains(ops[0].CardBody, attempt) || strings.Contains(ops[0].CardBody, "private endpoint") {
			t.Fatalf("retry did not reach Feishu as safe progress: %#v", ops)
		}
		if attempt == "2/5" && (ops[0].Kind != feishu.OperationUpdateCard || ops[0].MessageID != "om-progress") {
			t.Fatalf("retry appended a new card: %#v", ops)
		}
		svc.RecordExecCommandProgressSegment("surface-1", "thread-1", "turn-1", "", "om-progress")
		if !reflect.DeepEqual(before, executionState()) {
			t.Fatal("retry progress changed execution, output-seen, or queue state")
		}
	}
	if events := svc.ApplyAgentEvent("inst-1", reconnectNoticeForTest("Reconnecting... 2/5")); len(events) != 0 {
		t.Fatalf("duplicate retry refreshed the card: %#v", events)
	}
	if !reflect.DeepEqual(before, executionState()) {
		t.Fatal("duplicate progress changed execution")
	}
}

func TestReconnectProgressFinishesOnlyOnModelOutputOrTurnEnd(t *testing.T) {
	for _, terminal := range []string{"output", "reasoning_summary", "reasoning_content", "completed", "failed", "interrupted"} {
		t.Run(terminal, func(t *testing.T) {
			now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
			svc := newServiceForTest(&now)
			surface := setupAutoWhipSurface(t, svc)
			surface.AutoWhip.Enabled = false
			startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续", "turn-1")
			svc.ApplyAgentEvent("inst-1", reconnectNoticeForTest("Reconnecting... 1/5"))
			if terminal != "failed" {
				svc.RecordExecCommandProgressSegment("surface-1", "thread-1", "turn-1", "", "om-progress")
			}
			svc.ApplyAgentEvent("inst-1", agentproto.Event{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "command_execution", ItemID: "cmd-1", Delta: "still running"})
			if surface.ActiveExecProgress == nil || surface.ActiveExecProgress.Entries[0].Status != "running" {
				t.Fatal("tool output incorrectly declared model recovery")
			}
			event := agentproto.Event{Kind: agentproto.EventTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Status: terminal}
			if terminal == "output" {
				event = agentproto.Event{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "agent_message", ItemID: "answer-1", Delta: "继续处理"}
			} else if strings.HasPrefix(terminal, "reasoning_") {
				event = agentproto.Event{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: terminal, ItemID: "reason-1", Delta: "private reasoning"}
			}
			events := svc.ApplyAgentEvent("inst-1", event)
			var progress *control.ExecCommandProgress
			progressCount := 0
			for _, e := range events {
				if e.ExecCommandProgress != nil {
					progressCount++
					progress = e.ExecCommandProgress
				}
			}
			if progress == nil || progress.Timeline[0].Status == "running" || strings.Contains(progress.Timeline[0].Summary, "正在重连") {
				t.Fatalf("retry status remained after %s: %#v", terminal, progress)
			}
			if event.Kind == agentproto.EventTurnCompleted && progressCount != 1 {
				t.Fatalf("terminal event emitted %d progress operations, want one", progressCount)
			}
		})
	}
}

func TestReconnectProgressIgnoresHelpersStaleTurnsAndRespectsQuiet(t *testing.T) {
	for _, scenario := range []string{"helper", "stale", "other-thread", "blank-turn", "source-thread", "quiet"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
			svc := newServiceForTest(&now)
			surface := setupAutoWhipSurface(t, svc)
			startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续", "turn-1")
			event := reconnectNoticeForTest("Reconnecting... waiting for network")
			switch scenario {
			case "helper":
				event.TrafficClass = agentproto.TrafficClassInternalHelper
			case "stale":
				event.TurnID = "old-turn"
				event.ProtocolNotice.TurnID = "old-turn"
			case "other-thread":
				event.ThreadID = "other-thread"
				event.ProtocolNotice.ThreadID = "other-thread"
			case "blank-turn":
				svc.activeRemoteBinding("inst-1", "turn-1").TurnID = ""
			case "source-thread":
				binding := svc.activeRemoteBinding("inst-1", "turn-1")
				plan := remoteBindingPromptDispatchPlan(binding)
				plan.SourceThreadID = "thread-1"
				plan.SurfaceBindingPolicy = agentproto.SurfaceBindingPolicyKeepSurfaceSelection
				setRemoteBindingPromptDispatchPlan(binding, plan)
				setRemoteBindingExecutionThreadID(binding, "execution-thread")
				if !matchesRemoteBindingThread(binding, "thread-1") {
					t.Fatal("expected a detour whose source differs from its execution thread")
				}
			case "quiet":
				surface.Verbosity = state.SurfaceVerbosityQuiet
			}
			if events := svc.ApplyAgentEvent("inst-1", event); len(events) != 0 {
				t.Fatalf("unexpected visible progress: %#v", events)
			}
		})
	}
}

func TestReconnectProgressSurvivesCardRollover(t *testing.T) {
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	svc := newServiceForTest(&now)
	surface := setupAutoWhipSurface(t, svc)
	surface.Verbosity = state.SurfaceVerbosityVerbose
	startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续", "turn-1")
	svc.ApplyAgentEvent("inst-1", reconnectNoticeForTest("Reconnecting... 1/5"))
	svc.RecordExecCommandProgressSegmentWindow("surface-1", "thread-1", "turn-1", "", "om-first", 1, 1)
	svc.ApplyAgentEvent("inst-1", agentproto.Event{Kind: agentproto.EventItemStarted, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "command_execution", ItemID: "cmd-1", Metadata: map[string]any{"command": "go test"}})
	// This is the receipt returned when the projector opens the next segment.
	svc.RecordExecCommandProgressSegmentWindow("surface-1", "thread-1", "turn-1", "cmd-1", "om-second", 2, 2)
	projector := feishu.NewProjector()
	for _, event := range []agentproto.Event{
		reconnectNoticeForTest("Reconnecting... 2/5"),
		{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "agent_message", ItemID: "answer-1", Delta: "继续处理"},
	} {
		events := svc.ApplyAgentEvent("inst-1", event)
		if len(events) == 0 {
			t.Fatal("missing progress after rollover")
		}
		ops := projector.ProjectEvent("chat-1", events[0])
		if len(ops) != 1 || ops[0].Kind != feishu.OperationUpdateCard || ops[0].MessageID != "om-second" || !strings.Contains(ops[0].CardBody, "模型连接") {
			t.Fatalf("reconnect row disappeared from the active segment: %#v", ops)
		}
		if event.Kind == agentproto.EventItemDelta && strings.Contains(ops[0].CardBody, "正在重连") {
			t.Fatalf("rollover retained stale reconnect status: %#v", ops)
		}
	}
}

func TestReconnectProgressClosesBeforeTextAndNoticeBoundaries(t *testing.T) {
	for _, boundary := range []string{"terminal", "terminal-without-text", "next-message", "plan", "notice"} {
		t.Run(boundary, func(t *testing.T) {
			now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
			svc := newServiceForTest(&now)
			surface := setupAutoWhipSurface(t, svc)
			surface.AutoWhip.Enabled = false
			startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续", "turn-1")
			if boundary == "terminal" || boundary == "next-message" {
				svc.ApplyAgentEvent("inst-1", agentproto.Event{Kind: agentproto.EventItemCompleted, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "agent_message", ItemID: "answer-0", Metadata: map[string]any{"text": "前一段正文"}})
				if svc.pendingTurnTextItem("inst-1", "thread-1", "turn-1") == nil {
					t.Fatal("expected buffered assistant text")
				}
			}
			svc.ApplyAgentEvent("inst-1", reconnectNoticeForTest("Reconnecting... 1/5"))
			svc.RecordExecCommandProgressSegment("surface-1", "thread-1", "turn-1", "", "om-progress")
			now = now.Add(time.Minute)
			event := agentproto.Event{Kind: agentproto.EventTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1", Status: "completed"}
			switch boundary {
			case "next-message":
				event = agentproto.Event{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "agent_message", ItemID: "answer-1", Delta: "后一段正文"}
			case "plan":
				event = agentproto.Event{Kind: agentproto.EventTurnPlanUpdated, ThreadID: "thread-1", TurnID: "turn-1", PlanSnapshot: &agentproto.TurnPlanSnapshot{Steps: []agentproto.TurnPlanStep{{Step: "继续任务", Status: agentproto.TurnPlanStepStatusInProgress}}}}
			case "notice":
				event = agentproto.Event{Kind: agentproto.EventProtocolNotice, ThreadID: "thread-1", TurnID: "turn-1", ProtocolNotice: &agentproto.ProtocolNotice{Method: "guardianWarning", Kind: "guardian", ThreadID: "thread-1", TurnID: "turn-1", Summary: "An action was blocked."}}
			}
			events := svc.ApplyAgentEvent("inst-1", event)
			if len(events) == 0 || events[0].CanonicalKind() != eventcontract.KindExecCommandProgress {
				t.Fatalf("missing reconnect update before %s seals its card: %#v", boundary, events)
			}
			ops := feishu.NewProjector().ProjectEvent("chat-1", events[0])
			if len(ops) != 1 || ops[0].MessageID != "om-progress" || strings.Contains(ops[0].CardBody, "正在重连") {
				t.Fatalf("sealed card retained running reconnect status: %#v", ops)
			}
		})
	}
}

func TestCodexModelCapacityRetryUpdatesExistingFeishuProgress(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 18, 34, 0, time.FixedZone("local", 8*60*60))
	svc := newServiceForTest(&now)
	surface := setupAutoWhipSurface(t, svc)
	surface.Verbosity = state.SurfaceVerbosityNormal
	startRemoteTurnForAutoWhipTest(t, svc, "msg-1", "继续任务", "turn-1")
	svc.ApplySurfaceAction(control.Action{Kind: control.ActionTextMessage, SurfaceSessionID: "surface-1", MessageID: "msg-2", Text: "后续任务"})
	executionState := func() []byte {
		snapshot, err := json.Marshal([]any{surface.ActiveQueueItemID, surface.QueuedQueueItemIDs, surface.QueueItems, surface.DispatchMode, svc.activeRemoteBinding("inst-1", "turn-1")})
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	before := executionState()
	tr := codex.NewTranslator("inst-1")
	projector := feishu.NewProjector()

	for index, example := range []struct {
		metadata string
		want     string
	}{
		{metadata: `{"retryAtUnixMs":1796801054000,"presentationOnly":true}`, want: "模型满载，预计 15:24:14 重试"},
		{metadata: `{}`, want: "模型满载，正在等待重试"},
	} {
		frame := `{"method":"error","params":{"error":{"message":"Reconnecting... 1/5","additionalDetails":"private provider detail"},"willRetry":true,"threadId":"thread-1","turnId":"turn-1","modelCapacityRetry":` + example.metadata + `}}`
		observed, err := tr.ObserveServer([]byte(frame))
		if err != nil || observed.Suppress || len(observed.Events) != 1 {
			t.Fatalf("missing capacity progress event: %#v, %v", observed, err)
		}
		payload, err := json.Marshal(observed.Events[0])
		if err != nil {
			t.Fatal(err)
		}
		var notice agentproto.Event
		if err := json.Unmarshal(payload, &notice); err != nil {
			t.Fatal(err)
		}
		events := svc.ApplyAgentEvent("inst-1", notice)
		if len(events) != 1 || events[0].ExecCommandProgress == nil || events[0].SourceMessageID != "msg-1" {
			t.Fatalf("expected one progress event for the active turn: %#v", events)
		}
		if timeline := events[0].ExecCommandProgress.Timeline; len(timeline) != 1 || timeline[0].Summary != example.want {
			t.Fatalf("unexpected capacity retry progress: %#v", timeline)
		}
		ops := projector.ProjectEvent("chat-1", events[0])
		if len(ops) != 1 || !strings.Contains(ops[0].CardBody, example.want) || strings.Contains(ops[0].CardBody, "private provider detail") {
			t.Fatalf("capacity retry did not reach the Feishu card safely: %#v", ops)
		}
		if index == 0 {
			svc.RecordExecCommandProgressSegment("surface-1", "thread-1", "turn-1", "", "om-progress")
		} else if ops[0].Kind != feishu.OperationUpdateCard || ops[0].MessageID != "om-progress" {
			t.Fatalf("retry should update the same progress card: %#v", ops)
		}
		if duplicate := svc.ApplyAgentEvent("inst-1", observed.Events[0]); len(duplicate) != 0 {
			t.Fatalf("duplicate retry refreshed the card: %#v", duplicate)
		}
		if !reflect.DeepEqual(before, executionState()) {
			t.Fatal("capacity retry modified the active task or queue")
		}
	}

	events := svc.ApplyAgentEvent("inst-1", agentproto.Event{Kind: agentproto.EventItemDelta, ThreadID: "thread-1", TurnID: "turn-1", ItemKind: "agent_message", ItemID: "reply-1", Delta: "继续处理"})
	if len(events) == 0 || events[0].ExecCommandProgress == nil {
		t.Fatalf("capacity progress did not close before model output: %#v", events)
	}
	if entry := events[0].ExecCommandProgress.Timeline[0]; entry.Status != "completed" || entry.Summary != "已收到模型输出" {
		t.Fatalf("stale retry progress remained after model output: %#v", entry)
	}
}
