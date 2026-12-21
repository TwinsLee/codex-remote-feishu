package orchestrator

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func TestPredictionLogAdmission(t *testing.T) {
	for _, blocker := range []string{"active_goal", "capability", "none"} {
		t.Run(blocker, func(t *testing.T) {
			svc, sid, iid := predictionTestSetup(t)
			var during []agentproto.Event
			if blocker == "active_goal" {
				during = []agentproto.Event{{Kind: agentproto.EventThreadGoalUpdated, ThreadID: "thread-1",
					ThreadGoal: &agentproto.ThreadGoalUpdate{ThreadID: "thread-1", Status: "active"}}}
			}
			if blocker == "capability" {
				svc.root.Instances[iid].Capabilities.ThreadPrediction = false
			}
			var buf bytes.Buffer
			old := log.Writer()
			log.SetOutput(&buf)
			defer log.SetOutput(old)
			request := findAgentCommand(predictionCompleteTurn(t, svc, sid, iid, during...), predictionRequestKind)
			for i := 0; i < 10; i++ {
				svc.Tick(time.Now())
			}
			log.SetOutput(old)
			lines := buf.String()
			if blocker == "none" {
				if request == nil || strings.Contains(lines, "prediction result:") {
					t.Fatal("dispatched predictions belong to wrapper logging")
				}
				return
			}
			if request != nil {
				t.Fatal("unexpected prediction request")
			}
			if strings.Count(lines, "prediction result:") != 1 || !strings.Contains(lines, "outcome=skipped") || !strings.Contains(lines, "reason="+blocker) {
				t.Fatalf("missing one skip diagnostic for %s: %s", blocker, lines)
			}
		})
	}
}

func TestPredictionLogSkipPreservesSurface(t *testing.T) {
	svc, sid, iid := predictionTestSetup(t)
	surface := svc.root.Surfaces[sid]
	surface.Verbosity = ""
	svc.root.Instances[iid].Capabilities.ThreadPrediction = false
	svc.maybeRequestPrediction(&remoteTurnOutcome{Surface: surface, InstanceID: iid, ThreadID: "thread-1", TurnID: "turn-1", Status: "completed", Item: &state.QueueItemRecord{SourceKind: state.QueueItemSourceUser}})
	if surface.Verbosity != "" {
		t.Fatal("diagnosing an unsupported instance normalized surface state")
	}
}

func TestPredictionLogCatchUpSkip(t *testing.T) {
	svc, sid, _ := catchUpTestSetup(t)
	svc.root.Surfaces[sid].PendingTextInput = &state.PendingTextInputRecord{Text: "PRIVATE"}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	if findAgentCommand(catchUpPick(svc, sid, "thread-1"), predictionRequestKind) != nil {
		t.Fatal("unexpected request")
	}
	for i := 0; i < 10; i++ {
		svc.Tick(time.Now())
	}
	log.SetOutput(old)
	lines := buf.String()
	if strings.Count(lines, "prediction result:") != 1 || !strings.Contains(lines, "trigger=catch_up") || !strings.Contains(lines, "reason=catch_up_input") || strings.Contains(lines, "PRIVATE") {
		t.Fatalf("unexpected catch-up diagnostic: %s", lines)
	}
}
