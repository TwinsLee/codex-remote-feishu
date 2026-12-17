package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/render"
)

func TestAssistantBlockDeliveryFailureNotice(t *testing.T) {
	createErr := &feishu.APIError{API: "im.v1.message.create", Code: 2200, Msg: "internal error"}
	replyErr := &feishu.APIError{API: "im.v1.message.reply", Code: 230099, Msg: "card contains invalid image keys"}
	for _, tc := range []struct {
		name       string
		kind       render.BlockKind
		final      bool
		err        error
		wantNotice bool
	}{
		{"commentary", render.BlockAssistantMarkdown, false, createErr, false},
		{"code progress", render.BlockAssistantCode, false, context.DeadlineExceeded, false},
		{"final same error", render.BlockAssistantMarkdown, true, createErr, true},
		{"final invalid image", render.BlockAssistantMarkdown, true, replyErr, true},
		{"final code", render.BlockAssistantCode, true, context.DeadlineExceeded, true},
		{"unknown block", render.BlockKind("other"), false, createErr, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const surfaceID = "feishu:app-1:user:ou_test"
			var sent []feishu.Operation
			gateway := runtimeNoticeApplyGateway(func(ops []feishu.Operation) error {
				sent = append(sent, ops...)
				if len(sent) == 1 {
					return tc.err
				}
				return nil
			})
			app := New(":0", ":0", gateway, serverIdentityForTest())
			app.service.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, GatewayID: "app-1", SurfaceSessionID: surfaceID, ChatID: "oc_test", ActorUserID: "ou_test"})
			event := eventcontract.Event{
				SurfaceSessionID: surfaceID,
				Payload: eventcontract.BlockCommittedPayload{Block: render.Block{
					Kind: tc.kind, Text: "message", Final: tc.final, ThreadID: "thread", TurnID: "turn", ItemID: "item",
				}},
			}
			app.handleUIEvents(context.Background(), []eventcontract.Event{event})
			if tc.wantNotice {
				if len(sent) != 2 || !strings.Contains(sent[1].CardTitle, "链路错误") {
					t.Fatalf("expected a delivery attempt and a failure notice, got %#v", sent)
				}
			} else if len(sent) != 1 || sent[0].Kind != feishu.OperationSendText || len(app.pendingGlobalRuntimeNotices[surfaceID]) != 0 {
				t.Fatalf("expected one progress attempt and no immediate or pending alert, got %d operations, %d pending", len(sent), len(app.pendingGlobalRuntimeNotices[surfaceID]))
			}
		})
	}
}

func TestFailedProgressDoesNotMaskFinalDeliveryFailure(t *testing.T) {
	gateway := &finalDeliveryGateway{failures: 2}
	app, final := finalDeliveryTestApp(t, gateway)
	progress := final
	block := *final.Block
	block.ID, block.ItemID, block.Text, block.Final = "progress", "commentary", "working", false
	progress.Block = &block

	app.handleUIEvents(context.Background(), []eventcontract.Event{progress, final})
	if len(gateway.attempts) != 3 || gateway.attempts[0].Kind != feishu.OperationSendText ||
		gateway.attempts[1].DeliveryUUID == "" || !strings.Contains(gateway.attempts[2].CardTitle, "链路错误") {
		t.Fatalf("expected progress, reliable final and one failure notice, got %d attempts", len(gateway.attempts))
	}
	record := pendingFinalForTest(t, app)
	if len(app.finalDeliveries.records) != 1 || len(record.Parts) != 1 || record.Parts[0].MessageID != "" {
		t.Fatal("expected only the unacknowledged final to be pending")
	}
	if err := retryFinalForTest(t, app, record.ID); err != nil {
		t.Fatal(err)
	}
	if len(gateway.attempts) != 4 || gateway.attempts[3].DeliveryUUID != record.Parts[0].UUID ||
		app.finalDeliveries.records[record.ID].Parts[0].MessageID == "" {
		t.Fatal("expected only the original final to be retried and acknowledged")
	}
}

func TestDaemonFlushesGatewayFailureNoticeInSameBatch(t *testing.T) {
	gateway := &flakyGateway{failures: 1}
	app := New(":0", ":0", gateway, agentproto.ServerIdentity{})

	app.HandleAction(context.Background(), control.Action{
		Kind:             control.ActionListInstances,
		SurfaceSessionID: "feishu:app-1:chat:1",
		ChatID:           "chat-1",
		ActorUserID:      "user-1",
	})
	if len(gateway.operations) != 1 || !strings.Contains(gateway.operations[0].CardTitle, "链路错误") {
		t.Fatalf("expected one failure notice before another action is needed, got %#v", gateway.operations)
	}

	app.HandleAction(context.Background(), control.Action{
		Kind:             control.ActionListInstances,
		SurfaceSessionID: "feishu:app-1:chat:1",
		ChatID:           "chat-1",
		ActorUserID:      "user-1",
	})
	if len(gateway.operations) != 2 {
		t.Fatalf("expected one failure notice and current card without repeating either, got %#v", gateway.operations)
	}
	if !strings.Contains(gateway.operations[0].CardTitle, "链路错误") || gateway.operations[0].CardBody != "" || !strings.Contains(fmt.Sprint(gateway.operations[0].CardElements), "位置：gateway_apply") {
		t.Fatalf("expected queued gateway failure notice first, got %#v", gateway.operations[0])
	}
	if gateway.operations[0].AttentionText != "需要你回来处理：飞书投递失败。" || gateway.operations[0].AttentionUserID != "user-1" {
		t.Fatalf("expected queued gateway failure notice to carry attention, got %#v", gateway.operations[0])
	}
	if gateway.operations[1].CardTitle != "切换工作区与会话" {
		t.Fatalf("expected recovered response to be target picker card, got %#v", gateway.operations[1])
	}
	if !strings.Contains(fmt.Sprint(gateway.operations[1].CardElements), "当前还没有可切换的工作区") {
		t.Fatalf("expected recovered target picker to explain missing workspaces, got %#v", gateway.operations[1])
	}
	sawConfirmSwitch := false
	sawDisabledSwitch := false
	for _, button := range operationCardButtons(gateway.operations[1]) {
		textNode, _ := button["text"].(map[string]any)
		label, _ := textNode["content"].(string)
		switch label {
		case "切换":
			sawConfirmSwitch = true
			sawDisabledSwitch = button["disabled"] == true
		}
	}
	if !sawConfirmSwitch || !sawDisabledSwitch {
		t.Fatalf("expected recovered target picker to expose disabled switch action, got %#v", gateway.operations[1])
	}
}

type failingNoticeGateway struct {
	batches [][]feishu.Operation
}

func (g *failingNoticeGateway) Start(context.Context, feishu.ActionHandler) error { return nil }

func (g *failingNoticeGateway) Apply(_ context.Context, operations []feishu.Operation) error {
	g.batches = append(g.batches, append([]feishu.Operation(nil), operations...))
	return errors.New("lark temporarily unavailable")
}

func TestDaemonGatewayFailureNoticeAttemptsAreBounded(t *testing.T) {
	gateway := &failingNoticeGateway{}
	app := New(":0", ":0", gateway, serverIdentityForTest())
	app.HandleAction(context.Background(), control.Action{
		Kind:             control.ActionListInstances,
		SurfaceSessionID: "surface-1",
		ChatID:           "chat-1",
		ActorUserID:      "user-1",
	})
	if len(gateway.batches) != 2 {
		t.Fatalf("expected original response and one notice attempt only, got %d gateway calls", len(gateway.batches))
	}
	if len(gateway.batches[0]) != 1 || gateway.batches[0][0].CardTitle != "切换工作区与会话" ||
		len(gateway.batches[1]) != 1 || !strings.Contains(gateway.batches[1][0].CardTitle, "链路错误") {
		t.Fatalf("expected notice attempt without replaying the failed response, got %#v", gateway.batches)
	}
	if len(app.pendingGlobalRuntimeNotices["surface-1"]) != 1 {
		t.Fatalf("expected one retained notice after continued outage, got %#v", app.pendingGlobalRuntimeNotices)
	}
	app.HandleAction(context.Background(), control.Action{
		Kind:             control.ActionListInstances,
		SurfaceSessionID: "surface-1",
		ChatID:           "chat-1",
		ActorUserID:      "user-1",
	})
	if len(gateway.batches) != 4 || len(app.pendingGlobalRuntimeNotices["surface-1"]) != 1 {
		t.Fatalf("expected next action to attempt pending notice once without growing the queue, got %d calls and %#v", len(gateway.batches), app.pendingGlobalRuntimeNotices)
	}
}

type runtimeNoticeApplyGateway func([]feishu.Operation) error

func (runtimeNoticeApplyGateway) Start(context.Context, feishu.ActionHandler) error { return nil }

func (g runtimeNoticeApplyGateway) Apply(_ context.Context, operations []feishu.Operation) error {
	return g(operations)
}

func TestDaemonSerializesPendingRuntimeNoticeDelivery(t *testing.T) {
	for _, test := range []struct {
		name          string
		err           error
		retireGateway bool
		want          []string
	}{
		{name: "success", want: []string{"first notice", "blocked notice", "appended notice"}},
		{name: "retry", err: errors.New("lark temporarily unavailable"), want: []string{"first notice", "blocked notice", "blocked notice", "appended notice"}},
		{name: "gateway retired", retireGateway: true, want: []string{"first notice", "blocked notice", "appended notice"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			const surfaceID = "feishu:app-1:chat:1"
			attempts := make(chan string, 16)
			blocked := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var blockedOnce atomic.Bool
			gateway := runtimeNoticeApplyGateway(func(operations []feishu.Operation) error {
				for _, op := range operations {
					if op.CardTitle == "切换工作区与会话" {
						continue
					}
					attempts <- op.CardTitle
					if op.CardTitle == "blocked notice" && blockedOnce.CompareAndSwap(false, true) {
						close(blocked)
						<-release
						return test.err
					}
				}
				return nil
			})
			app := New(":0", ":0", gateway, serverIdentityForTest())
			act := func() {
				app.HandleAction(context.Background(), control.Action{
					Kind: control.ActionListInstances, SurfaceSessionID: surfaceID, ChatID: "chat-1", ActorUserID: "user-1",
				})
			}
			queueNotice := func(title string) {
				app.mu.Lock()
				defer app.mu.Unlock()
				app.queueGlobalRuntimeNoticeLocked(eventcontract.Event{
					Kind: eventcontract.KindNotice, SurfaceSessionID: surfaceID,
					Notice: &control.Notice{
						Code: "gateway_apply_failed", Title: title, Text: "飞书回显投递失败。",
						DeliveryClass:    control.NoticeDeliveryClassGlobalRuntime,
						DeliveryFamily:   control.NoticeDeliveryFamilyGatewayApplyFailure,
						DeliveryDedupKey: title,
					},
				})
			}
			queueNotice("first notice")
			queueNotice("blocked notice")
			firstDone := make(chan struct{})
			go func() {
				act()
				close(firstDone)
			}()
			defer func() {
				unblock()
				<-firstDone
			}()
			select {
			case <-blocked:
			case <-time.After(3 * time.Second):
				t.Fatal("initial flush never reached the second notice")
			}

			concurrentDone := make(chan struct{})
			go func() {
				if test.retireGateway {
					app.mu.Lock()
					app.purgeFeishuGatewayRuntimeStateLocked("app-1", nil)
					app.mu.Unlock()
				}
				queueNotice("appended notice")
				act()
				close(concurrentDone)
			}()
			defer func() {
				unblock()
				<-concurrentDone
			}()
			select {
			case <-concurrentDone:
			case <-time.After(3 * time.Second):
				t.Fatal("concurrent action waited for the in-flight notice")
			}
			wantWhileBlocked := 2
			if test.retireGateway {
				// The replacement gateway can deliver without waiting for the retired gateway.
				wantWhileBlocked++
			}
			if got := len(attempts); got != wantWhileBlocked {
				t.Errorf("notice attempts while old delivery was blocked = %d, want %d", got, wantWhileBlocked)
			}
			unblock()
			<-firstDone
			if test.err != nil {
				act()
			}

			close(attempts)
			var got []string
			for title := range attempts {
				got = append(got, title)
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("notice attempts = %v, want %v", got, test.want)
			}
		})
	}
}

func TestQueueGatewayFailureNoticeRetryabilityAndSafeGuidance(t *testing.T) {
	for _, test := range []struct {
		name          string
		err           error
		wantRetryable bool
	}{
		{
			name: "invalid card patch",
			err: fmt.Errorf("apply: %w", &feishu.APIError{
				API: "im.v1.message.patch", Code: 230001, Msg: "This message is NOT a card",
			}),
		},
		{
			name: "non-card patch from Feishu extended reason",
			err: &feishu.APIError{
				API: "im.v1.message.patch", Code: 230001,
				Msg: "Your request contains an invalid request parameter, ext=This message is NOT a card.",
			},
		},
		{
			name: "unclassified parameter error",
			err: &feishu.APIError{
				API: "im.v1.message.patch", Code: 230001, Msg: "unknown parameter error",
			},
			wantRetryable: true,
		},
		{name: "network error", err: errors.New("connection reset"), wantRetryable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := New(":0", ":0", &recordingGateway{}, serverIdentityForTest())
			app.queueGatewayFailureNotice(eventcontract.Event{
				Kind: eventcontract.KindNotice, SurfaceSessionID: "surface-1",
			}, test.err)
			pending := app.pendingGlobalRuntimeNotices["surface-1"]
			if len(pending) != 1 || pending[0].Notice == nil {
				t.Fatalf("expected one queued failure notice, got %#v", pending)
			}
			text := pending[0].Notice.Text
			if got := strings.Contains(text, "可重试：是"); got != test.wantRetryable {
				t.Fatalf("retryable=%t, want %t: %s", got, test.wantRetryable, text)
			}
			if !strings.Contains(text, "先查询当前状态") || !strings.Contains(text, "勿重复提交原操作") {
				t.Fatalf("expected guidance to confirm state before any repeated operation: %s", text)
			}
		})
	}
}
