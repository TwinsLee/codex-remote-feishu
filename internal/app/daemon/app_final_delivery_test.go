package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	previewpkg "github.com/kxn/codex-remote-feishu/internal/adapter/feishu/preview"
	"github.com/kxn/codex-remote-feishu/internal/app/daemon/feishubotidentity"
	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	"github.com/kxn/codex-remote-feishu/internal/core/render"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

type finalDeliveryGateway struct {
	mu         sync.Mutex
	failures   int
	failAt     int
	noID       bool
	ackLost    bool
	permission bool
	appID      string
	hook       func()
	attempts   []feishu.Operation
	accepted   map[string]string
	operations []feishu.Operation
	delivered  chan struct{}
}

func (g *finalDeliveryGateway) Start(context.Context, feishu.ActionHandler) error { return nil }
func (g *finalDeliveryGateway) MessageDeliveryIdentity(string) (feishu.MessageDeliveryIdentity, error) {
	appID := g.appID
	if appID == "" {
		appID = "cli_test"
	}
	return feishu.MessageDeliveryIdentity{AppID: appID, Generation: 1}, nil
}
func (g *finalDeliveryGateway) Apply(_ context.Context, ops []feishu.Operation) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.attempts = append(g.attempts, ops...)
	if g.permission {
		return &feishu.APIError{API: "im.v1.message.reply", Code: 99990001, Msg: "permission denied"}
	}
	if g.failures > 0 || (g.failAt > 0 && len(g.attempts) == g.failAt) {
		g.failures--
		return errors.New("offline")
	}
	for i := range ops {
		if g.accepted == nil {
			g.accepted = map[string]string{}
		}
		key := ops[i].DeliveryUUID
		if g.accepted[key] == "" {
			g.accepted[key] = fmt.Sprintf("om_final_%d", len(g.accepted)+1)
		}
		if !g.noID {
			ops[i].MessageID = g.accepted[key]
		}
	}
	if g.hook != nil {
		hook := g.hook
		g.hook = nil
		hook()
	}
	if g.ackLost {
		g.ackLost = false
		return errors.New("response lost after server accepted")
	}
	g.operations = append(g.operations, ops...)
	select {
	case g.delivered <- struct{}{}:
	default:
	}
	return nil
}

func pendingFinalForTest(t *testing.T, a *App) finalDeliveryRecord {
	t.Helper()
	for _, record := range a.finalDeliveries.records {
		return record
	}
	t.Fatal("missing final receipt")
	return finalDeliveryRecord{}
}

func retryFinalForTest(t *testing.T, a *App, id string) error {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sendFinalDeliveryLocked(context.Background(), id)
}

func TestFinalDeliveryReloadKeepsUUIDAndDoesNotResendCompleted(t *testing.T) {
	g := &finalDeliveryGateway{ackLost: true}
	a, event := finalDeliveryTestApp(t, g)
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("expected ambiguous delivery")
	}
	old := pendingFinalForTest(t, a)
	reloaded, _ := finalDeliveryTestApp(t, g)
	reloaded.headlessRuntime.Paths.StateDir = a.headlessRuntime.Paths.StateDir
	reloaded.service.Surface(event.SurfaceSessionID).ClaimedWorkspaceKey = a.service.Surface(event.SurfaceSessionID).ClaimedWorkspaceKey
	if err := reloaded.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
	if len(g.accepted) != 1 || len(g.attempts) != 2 {
		t.Fatalf("delivery duplicated: accepted=%d attempts=%d", len(g.accepted), len(g.attempts))
	}
	if g.attempts[0].DeliveryUUID != old.Parts[0].UUID || g.attempts[1].DeliveryUUID != old.Parts[0].UUID || *g.attempts[0].FrozenMessage != *g.attempts[1].FrozenMessage {
		t.Fatal("retry changed idempotency identity or content")
	}
}

func TestFinalDeliveryPartialACKSurvivesRestart(t *testing.T) {
	g := &finalDeliveryGateway{failAt: 2}
	a, event := finalDeliveryTestApp(t, g)
	event.Block.Text = strings.Repeat("A long final answer paragraph.\n", 3000)
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("expected second chunk failure")
	}
	record := pendingFinalForTest(t, a)
	if len(record.Parts) < 2 || record.Parts[0].MessageID == "" || record.Parts[1].MessageID != "" {
		t.Fatal("partial ACK not persisted")
	}
	reloaded, _ := finalDeliveryTestApp(t, g)
	reloaded.headlessRuntime.Paths.StateDir = a.headlessRuntime.Paths.StateDir
	reloaded.service.Surface(event.SurfaceSessionID).ClaimedWorkspaceKey = a.service.Surface(event.SurfaceSessionID).ClaimedWorkspaceKey
	if err := reloaded.loadFinalDeliveriesLocked(); err != nil {
		t.Fatal(err)
	}
	if err := retryFinalForTest(t, reloaded, record.ID); err != nil {
		t.Fatal(err)
	}
	firstAttempts := 0
	for _, op := range g.attempts {
		if op.DeliveryUUID == record.Parts[0].UUID {
			firstAttempts++
		}
	}
	if firstAttempts != 1 || len(g.accepted) != len(record.Parts) {
		t.Fatalf("partial resend: firstAttempts=%d accepted=%d parts=%d", firstAttempts, len(g.accepted), len(record.Parts))
	}
}

func TestFinalDeliveryDetachCancelsWithoutChangingSelection(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	_ = a.deliverUIEvent(event)
	id := pendingFinalForTest(t, a).ID
	a.HandleAction(context.Background(), control.Action{Kind: control.ActionDetach, GatewayID: "app-1", SurfaceSessionID: event.SurfaceSessionID, ChatID: "oc_test", ActorUserID: "ou_test", Inbound: &control.ActionInboundMeta{MessageCreateTime: time.Now()}})
	surface := a.service.Surface(event.SurfaceSessionID)
	if surface.SelectedThreadID != "" || surface.AttachedInstanceID != "" {
		t.Fatal("detach did not clear selection")
	}
	before := len(g.attempts)
	if err := retryFinalForTest(t, a, id); err != nil {
		t.Fatal(err)
	}
	if len(g.attempts) != before || a.finalDeliveries.records[id].Stopped == "" {
		t.Fatal("detached output was retried")
	}
}

func TestFinalDeliveryReviewOutputUsesOriginalSurfaceRoute(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	event.Block.ThreadID = "review-branch"
	_ = a.deliverUIEvent(event)
	record := pendingFinalForTest(t, a)
	if err := retryFinalForTest(t, a, record.ID); err != nil {
		t.Fatal(err)
	}
	if a.service.Surface(event.SurfaceSessionID).SelectedThreadID != "thread-1" || !a.finalDeliveries.records[record.ID].complete() {
		t.Fatal("review branch delivery changed or rejected parent route")
	}
}

func TestFinalDeliveryPermissionAndMissingMessageIDAreNotACK(t *testing.T) {
	for _, mode := range []string{"permission", "missing id"} {
		t.Run(mode, func(t *testing.T) {
			g := &finalDeliveryGateway{permission: mode == "permission", noID: mode == "missing id"}
			a, event := finalDeliveryTestApp(t, g)
			if err := a.deliverUIEvent(event); err == nil {
				t.Fatal("failed delivery was reported as ACK")
			}
			if pendingFinalForTest(t, a).complete() {
				t.Fatal("failed delivery marked complete")
			}
		})
	}
}

func TestFinalDeliveryACKWriteFailureRetainsSameUUID(t *testing.T) {
	g := &finalDeliveryGateway{}
	a, event := finalDeliveryTestApp(t, g)
	path := filepath.Join(a.headlessRuntime.Paths.StateDir, finalDeliveryFileName)
	var raw []byte
	g.hook = func() {
		var err error
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err = os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("expected ACK persist failure")
	}
	record := pendingFinalForTest(t, a)
	if record.complete() {
		t.Fatal("ACK became durable despite failed write")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := retryFinalForTest(t, a, record.ID); err != nil {
		t.Fatal(err)
	}
	if len(g.accepted) != 1 || len(g.attempts) != 2 || g.attempts[0].DeliveryUUID != g.attempts[1].DeliveryUUID {
		t.Fatal("ACK recovery duplicated accepted output")
	}
}

func TestFinalDeliverySuccessfulHistoryDoesNotBlockNewAnswers(t *testing.T) {
	g := &finalDeliveryGateway{}
	a, event := finalDeliveryTestApp(t, g)
	for i := 0; i < maxFinalDeliveryRecords+1; i++ {
		event.Block.ItemID = fmt.Sprint(i)
		if err := a.deliverUIEvent(event); err != nil {
			t.Fatalf("answer %d blocked by successful history: %v", i, err)
		}
	}
}

func TestFinalDeliveryGroupMemberStatusDoesNotCancelAnswer(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	_ = a.deliverUIEvent(event)
	id := pendingFinalForTest(t, a).ID
	a.service.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, GatewayID: "app-1", SurfaceSessionID: event.SurfaceSessionID, ChatID: "oc_test", ActorUserID: "ou_other"})
	a.cancelChangedFinalDeliveriesLocked(nil)
	if a.finalDeliveries.records[id].Stopped != "" {
		t.Fatal("another group member cancelled the original answer")
	}
	if err := retryFinalForTest(t, a, id); err != nil {
		t.Fatal(err)
	}
}

func TestFinalDeliveryLateACKDoesNotRestoreDetachedCardOwner(t *testing.T) {
	g := &finalDeliveryGateway{}
	a, event := finalDeliveryTestApp(t, g)
	g.hook = func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.service.ApplySurfaceAction(control.Action{Kind: control.ActionDetach, GatewayID: "app-1", SurfaceSessionID: event.SurfaceSessionID, ChatID: "oc_test", ActorUserID: "ou_test"})
		a.cancelChangedFinalDeliveriesLocked(map[string]bool{event.SurfaceSessionID: true})
	}
	if err := a.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
	if len(a.service.Surface(event.SurfaceSessionID).RecentFinalCards) != 0 {
		t.Fatal("late ACK recreated a detached final card owner")
	}
	if !pendingFinalForTest(t, a).complete() {
		t.Fatal("late ACK delivery fact was not saved")
	}
}

type finalImagePreviewPublisher struct{}

func (finalImagePreviewPublisher) IssueScopePrefix(context.Context, previewpkg.WebPreviewGrantRequest) (string, error) {
	return "https://preview.example/g/test/", nil
}

func TestFinalDeliveryFreezesImagePreviewAsLink(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	root := a.headlessRuntime.Paths.StateDir
	for name, data := range map[string]string{"index.html": "<html>demo</html>", "preview.png": "\x89PNG\r\n\x1a\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	previewer := previewpkg.NewDriveMarkdownPreviewer(nil, previewpkg.MarkdownPreviewConfig{
		ProcessCWD: root, StatePath: filepath.Join(root, "preview.json"), CacheDir: filepath.Join(root, "cache"),
	})
	a.SetFinalBlockPreviewer(previewer)
	previewer.SetWebPreviewPublisher(finalImagePreviewPublisher{})
	event.Block.Text = "[原型](<./index.html>)\n\n![截图](<./preview.png>)\n\n正文"
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("expected the first delivery to fail")
	}
	record := pendingFinalForTest(t, a)
	if len(record.Parts) != 1 || record.Parts[0].MessageID != "" {
		t.Fatal("expected one pending card")
	}
	card := record.Parts[0].Message.Content
	if !strings.Contains(card, "[原型](https://preview.example/") || !strings.Contains(card, "[截图](https://preview.example/") ||
		strings.Contains(card, "![") || !strings.Contains(card, "正文") {
		t.Fatalf("expected both preview links and the original prose in the frozen card: %s", card)
	}
	if err := retryFinalForTest(t, a, record.ID); err != nil {
		t.Fatal(err)
	}
	if len(g.attempts) != 2 || g.attempts[1].FrozenMessage.Content != card || !pendingFinalForTest(t, a).complete() {
		t.Fatal("retry must send the same safe card and record its acknowledgement")
	}
}

func TestFinalDeliveryPreservesSecondChancePreview(t *testing.T) {
	g := &finalDeliveryGateway{delivered: make(chan struct{}, 8)}
	a, event := finalDeliveryTestApp(t, g)
	p := &secondChancePreviewer{secondText: "finished preview", secondStart: make(chan struct{}, 1), secondDone: make(chan struct{})}
	a.SetFinalBlockPreviewer(p)
	a.finalPreviewTimeout = 10 * time.Millisecond
	if err := a.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.secondStart:
	case <-time.After(time.Second):
		t.Fatal("second-chance preview was dropped")
	}
	<-p.secondDone
}

func TestFinalDeliveryRetiredBotCannotReusePendingOutput(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	dir := a.headlessRuntime.Paths.StateDir
	a.configureFeishuBotIdentityStateLocked(dir)
	a.configureBotCapabilitySettingsStateLocked(dir)
	a.configureFeishuRoomStateLocked(dir)
	a.configureSurfaceResumeStateLocked(dir)
	if err := a.feishuBotIdentityState.store.Put(feishubotidentity.Record{GatewayID: "app-1", AppID: "cli_test", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	_ = a.deliverUIEvent(event)
	id := pendingFinalForTest(t, a).ID
	transition, err := a.planFeishuBotIdentityTransition("app-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.commitFeishuBotIdentityTransition(transition); err != nil {
		t.Fatal(err)
	}
	if a.finalDeliveries.records[id].Stopped == "" {
		t.Fatal("retired bot retained live output receipt")
	}
}

func TestFinalDeliveryStopsAfterRouteChangeOrClockBudget(t *testing.T) {
	for _, mode := range []string{"use", "expiry", "clock backwards", "monotonic expiry"} {
		t.Run(mode, func(t *testing.T) {
			g := &finalDeliveryGateway{failures: 1}
			a, event := finalDeliveryTestApp(t, g)
			_ = a.deliverUIEvent(event)
			record := pendingFinalForTest(t, a)
			switch mode {
			case "use":
				a.service.Surface(event.SurfaceSessionID).SelectedThreadID = "other-thread"
			case "expiry":
				record.ExpiresAt = time.Now().Add(-time.Second)
				a.finalDeliveries.records[record.ID] = record
			case "clock backwards":
				record.LastAttemptAt = time.Now().Add(time.Minute)
				a.finalDeliveries.records[record.ID] = record
			case "monotonic expiry":
				a.finalDeliveries.deadlines[record.ID] = time.Now().Add(-time.Second)
			}
			if err := retryFinalForTest(t, a, record.ID); err != nil {
				t.Fatal(err)
			}
			if len(g.attempts) != 1 || a.finalDeliveries.records[record.ID].Stopped == "" {
				t.Fatal("stale or expired output was sent")
			}
		})
	}
}

func TestFinalDeliveryRecoveryClearsOnlyItsOwnQueuedFailure(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	// Orchestrator output normally derives the gateway from the surface.
	event.GatewayID = ""
	event.Meta.Target.GatewayID = ""
	err := a.deliverUIEvent(event)
	if err == nil {
		t.Fatal("expected failure")
	}
	a.queueGatewayFailureNotice(event, err)
	a.queueGatewayFailureNotice(eventcontract.Event{Kind: eventcontract.KindSnapshot, SurfaceSessionID: event.SurfaceSessionID}, errors.New("another card failed"))
	record := pendingFinalForTest(t, a)
	if err = retryFinalForTest(t, a, record.ID); err != nil {
		t.Fatal(err)
	}
	if len(a.pendingGlobalRuntimeNotices[event.SurfaceSessionID]) != 1 {
		t.Fatal("recovered final left its stale error or removed unrelated failure")
	}
}

func TestFinalDeliveryRetirementRetryCommitsPreviouslyFailedCancellation(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	_ = a.deliverUIEvent(event)
	record := pendingFinalForTest(t, a)
	path := filepath.Join(a.headlessRuntime.Paths.StateDir, finalDeliveryFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = a.retireFinalDeliveriesLocked("app-1"); err == nil {
		t.Fatal("expected cancellation persist failure")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = a.retireFinalDeliveriesLocked("app-1"); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := finalDeliveryTestApp(t, g)
	reloaded.headlessRuntime.Paths.StateDir = a.headlessRuntime.Paths.StateDir
	if err = reloaded.loadFinalDeliveriesLocked(); err != nil {
		t.Fatal(err)
	}
	if reloaded.finalDeliveries.records[record.ID].Stopped == "" {
		t.Fatal("identity retirement retry skipped its uncommitted cancellation")
	}
}

type finalNoticeBlockingGateway struct {
	*finalDeliveryGateway
	started, release chan struct{}
}

func (g *finalNoticeBlockingGateway) Apply(ctx context.Context, ops []feishu.Operation) error {
	if len(ops) > 0 && ops[0].DeliveryUUID == "" {
		close(g.started)
		<-g.release
	}
	return g.finalDeliveryGateway.Apply(ctx, ops)
}

func TestFinalDeliveryRecoveryRetiresInFlightFailureNoticeFlush(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	err := a.deliverUIEvent(event)
	a.queueGatewayFailureNotice(event, err)
	a.queueGatewayFailureNotice(eventcontract.Event{Kind: eventcontract.KindSnapshot, SurfaceSessionID: event.SurfaceSessionID}, errors.New("unrelated failure"))
	blocked := &finalNoticeBlockingGateway{finalDeliveryGateway: g, started: make(chan struct{}), release: make(chan struct{})}
	a.gateway = blocked
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.flushPendingGlobalRuntimeNoticesLocked(event.SurfaceSessionID)
	}()
	<-blocked.started
	if err = retryFinalForTest(t, a, pendingFinalForTest(t, a).ID); err != nil {
		t.Fatal(err)
	}
	close(blocked.release)
	if p := <-done; p != nil {
		t.Fatalf("failure notice flush panicked after final ACK: %v", p)
	}
	if len(a.pendingGlobalRuntimeNotices[event.SurfaceSessionID]) != 1 {
		t.Fatal("old in-flight flush discarded an unrelated notice")
	}
}

func TestFinalDeliveryRecoveryKeepsUnrelatedInFlightNoticeACK(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	err := a.deliverUIEvent(event)
	a.queueGatewayFailureNotice(eventcontract.Event{Kind: eventcontract.KindSnapshot, SurfaceSessionID: event.SurfaceSessionID}, errors.New("unrelated first"))
	a.queueGatewayFailureNotice(event, err)
	blocked := &finalNoticeBlockingGateway{finalDeliveryGateway: g, started: make(chan struct{}), release: make(chan struct{})}
	a.gateway = blocked
	done := make(chan struct{})
	go func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		defer close(done)
		a.flushPendingGlobalRuntimeNoticesLocked(event.SurfaceSessionID)
	}()
	<-blocked.started
	if err = retryFinalForTest(t, a, pendingFinalForTest(t, a).ID); err != nil {
		t.Fatal(err)
	}
	close(blocked.release)
	<-done
	if len(a.pendingGlobalRuntimeNotices[event.SurfaceSessionID]) != 0 {
		t.Fatal("successful unrelated notice was left queued for duplicate delivery")
	}
}

func TestFinalDeliveryTombstoneGCDoesNotRemoveInFlightReceipt(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1}
	a, event := finalDeliveryTestApp(t, g)
	_ = a.deliverUIEvent(event)
	record := pendingFinalForTest(t, a)
	record.Stopped = "surface_target_cleared"
	record.CreatedAt = time.Now().Add(-2 * time.Hour)
	record.ExpiresAt = record.CreatedAt.Add(finalDeliveryRetryWindow)
	a.finalDeliveries.records[record.ID] = record
	a.finalDeliveries.inflight[record.ID] = func() {}
	defer delete(a.finalDeliveries.inflight, record.ID)
	for i := 0; i <= maxFinalDeliveryTombstones; i++ {
		tomb := record
		tomb.ID = fmt.Sprintf("tomb-%d", i)
		tomb.CreatedAt = time.Now().Add(-time.Hour)
		tomb.Parts = []finalDeliveryPart{{UUID: tomb.ID, MessageID: "om_done"}}
		a.finalDeliveries.records[tomb.ID] = tomb
	}
	if err := a.saveFinalDeliveryLocked(record); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.finalDeliveries.records[record.ID]; !ok {
		t.Fatal("garbage collection removed a receipt whose ACK is in flight")
	}
}

type durableReceiptPreviewer struct {
	a *App
	t *testing.T
}

func (p durableReceiptPreviewer) RewriteFinalBlock(_ context.Context, req previewpkg.FinalBlockPreviewRequest) (previewpkg.FinalBlockPreviewResult, error) {
	p.t.Helper()
	raw, err := os.ReadFile(filepath.Join(p.a.headlessRuntime.Paths.StateDir, finalDeliveryFileName))
	if err != nil || !strings.Contains(string(raw), "already generated answer") {
		p.t.Error("source final was not durable before preview")
	}
	p.a.mu.Lock()
	p.a.service.Surface(req.SurfaceSessionID).SelectedThreadID = "changed-during-preview"
	p.a.cancelChangedFinalDeliveriesLocked(nil)
	p.a.mu.Unlock()
	return previewpkg.FinalBlockPreviewResult{Block: req.Block}, nil
}

func TestFinalDeliveryReceiptPrecedesPreviewAndDoesNotRetarget(t *testing.T) {
	g := &finalDeliveryGateway{}
	a, event := finalDeliveryTestApp(t, g)
	a.SetFinalBlockPreviewer(durableReceiptPreviewer{a: a, t: t})
	if err := a.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
	if len(g.attempts) != 0 || pendingFinalForTest(t, a).Stopped == "" {
		t.Fatal("final was retargeted after preview released lock")
	}
}

func TestFinalDeliveryCorruptStoreIsPreservedAndCanBeRepaired(t *testing.T) {
	g := &finalDeliveryGateway{}
	a, event := finalDeliveryTestApp(t, g)
	path := filepath.Join(a.headlessRuntime.Paths.StateDir, finalDeliveryFileName)
	if err := os.WriteFile(path, []byte("broken state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("corrupt receipt store was ignored")
	}
	if len(g.attempts) != 0 {
		t.Fatal("sent without durable receipt")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "broken state" {
		t.Fatal("corrupt store was overwritten")
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"records":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverUIEvent(event); err != nil {
		t.Fatal(err)
	}
}

func finalDeliveryTestApp(t *testing.T, g *finalDeliveryGateway) (*App, eventcontract.Event) {
	t.Helper()
	a := New(":0", ":0", g, serverIdentityForTest())
	a.headlessRuntime.Paths.StateDir = t.TempDir()
	t.Cleanup(func() {
		a.mu.Lock()
		a.shuttingDown = true
		a.stopFinalDeliveryWorkersLocked()
		a.mu.Unlock()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a.mu.Lock()
			done := len(a.finalDeliveries.inflight) == 0
			a.mu.Unlock()
			if done {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("final delivery worker did not stop")
	})
	a.service.ApplySurfaceAction(control.Action{Kind: control.ActionStatus, GatewayID: "app-1", SurfaceSessionID: "feishu:app-1:chat:oc_test", ChatID: "oc_test", ActorUserID: "ou_test"})
	a.service.UpsertInstance(&state.InstanceRecord{InstanceID: "inst-1", WorkspaceRoot: a.headlessRuntime.Paths.StateDir, WorkspaceKey: a.headlessRuntime.Paths.StateDir, Online: true, Threads: map[string]*state.ThreadRecord{"thread-1": {ThreadID: "thread-1", Loaded: true, CWD: a.headlessRuntime.Paths.StateDir}}})
	s := a.service.Surface("feishu:app-1:chat:oc_test")
	s.AttachedInstanceID = "inst-1"
	s.SelectedThreadID = "thread-1"
	s.ClaimedWorkspaceKey = state.ResolveWorkspaceClaimKey(a.headlessRuntime.Paths.StateDir)
	a.sendAgentCommand = func(string, agentproto.Command) error { t.Error("delivery replayed an agent command"); return nil }
	return a, eventcontract.Event{Kind: eventcontract.KindBlockCommitted, GatewayID: "app-1", SurfaceSessionID: s.SurfaceSessionID, SourceMessageID: "om_question", Block: &render.Block{ID: "block-1", InstanceID: "inst-1", ThreadID: "thread-1", TurnID: "turn-1", ItemID: "item-1", Kind: render.BlockAssistantMarkdown, Text: "The already generated answer", Final: true}}
}

func TestFinalDeliveryFailureIsPersistedAndRecovered(t *testing.T) {
	g := &finalDeliveryGateway{failures: 1, delivered: make(chan struct{}, 4)}
	a, event := finalDeliveryTestApp(t, g)
	if err := a.deliverUIEvent(event); err == nil {
		t.Fatal("expected initial delivery failure")
	}
	if _, err := os.Stat(filepath.Join(a.headlessRuntime.Paths.StateDir, "feishu-final-deliveries.json")); err != nil {
		t.Fatalf("failed final answer was lost instead of persisted: %v", err)
	}
	a.onTick(context.Background(), time.Now().Add(10*time.Second))
	select {
	case <-g.delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("final answer was not retried after recovery")
	}
}
