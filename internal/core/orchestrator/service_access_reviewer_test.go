package orchestrator

import (
	"strings"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

func TestAccessAutoCardAppliesOnlyToCurrentSessionAndSeals(t *testing.T) {
	now := time.Now()
	svc := newServiceForTest(&now)
	id := "feishu:app-1:user:ou_a"
	other := "feishu:app-1:user:ou_b"
	for _, user := range []string{"ou_a", "ou_b"} {
		svc.MaterializeSurfaceResumeContract("feishu:app-1:user:"+user, "app-1", user, user, state.HeadlessCodexSurfaceBackendContract(state.NativeCodexProfileID), "", state.PlanModeSettingOff)
	}
	action := privateCapabilityAction(control.ActionAccessCommand, "app-1", "ou_a", "/access auto")
	action.CatalogFamilyID = control.FeishuCommandAccess
	action.CatalogVariantID = "access.codex.normal"
	action.CatalogBackend = agentproto.BackendCodex
	action.MessageID = "om-access-1"
	action.Inbound = &control.ActionInboundMeta{CardDaemonLifecycleID: "life-1", CardCallback: true}
	events := svc.ApplySurfaceAction(action)
	if len(events) != 1 || !events[0].InlineReplaceCurrentCard {
		t.Fatalf("expected in-place action feedback: %#v", events)
	}
	catalog := commandCatalogFromEvent(t, events[0])
	summary := commandCatalogSummaryText(catalog)
	if catalog.Interactive || !catalog.Sealed || !strings.Contains(summary, "自动审核") || !strings.Contains(summary, "重新发送 /access") {
		t.Fatalf("card must seal with new mode and reopen hint: %q", summary)
	}
	// The detached permission page resolves settings without an attached instance.
	next := func(surfaceID string) control.PromptRouteSummary {
		return svc.resolveNextPromptSummary(nil, svc.root.Surfaces[surfaceID], "", "", state.ModelConfigRecord{})
	}
	if got := next(id); got.OverrideAccessMode != agentproto.AccessModeAutoReview || got.EffectiveAccessMode != agentproto.AccessModeAutoReview {
		t.Fatalf("next prompt: %#v", got)
	}
	if next(other).OverrideAccessMode != "" || svc.root.BotCapabilitySettings[state.BotCapabilitySettingsKey("app-1")].PromptOverride.AccessMode != "" {
		t.Fatal("access leaked to another session")
	}
	svc.ApplySurfaceAction(privateCapabilityAction(control.ActionAccessCommand, "app-1", "ou_a", "/access clear"))
	if got := next(id); got.OverrideAccessMode != "" || got.EffectiveAccessMode != agentproto.AccessModeFullAccess {
		t.Fatalf("clear: %#v", got)
	}
	svc.RestoreSurfaceSessionSettings(id, agentproto.AccessModeAutoReview, state.PlanModeSettingOff, false)
	if got := next(id).EffectiveAccessMode; got != agentproto.AccessModeAutoReview {
		t.Fatalf("restored mode = %s", got)
	}
}

func TestAccessAutoRejectedOutsideCodex(t *testing.T) {
	for _, contract := range []state.SurfaceBackendContract{state.HeadlessClaudeSurfaceBackendContract("devseek"), state.HeadlessOpenCodeSurfaceBackendContract("op_team")} {
		now := time.Now()
		svc := newServiceForTest(&now)
		id := "feishu:app-1:user:ou_a"
		svc.MaterializeSurfaceResumeContract(id, "app-1", "ou_a", "ou_a", contract, "", state.PlanModeSettingOff)
		for _, value := range []string{"auto", "auto_review", "auto-review"} {
			events := svc.ApplySurfaceAction(privateCapabilityAction(control.ActionAccessCommand, "app-1", "ou_a", "/access "+value))
			if len(events) == 0 || svc.root.Surfaces[id].PromptOverride.AccessMode != "" {
				t.Fatalf("%s accepted %s", contract.Backend, value)
			}
		}
		restored := state.NormalizePromptOverrideForBackend(contract.Backend, state.ModelConfigRecord{AccessMode: agentproto.AccessModeAutoReview})
		if restored.AccessMode != agentproto.AccessModeConfirm {
			t.Fatalf("%s widened restored access to %s", contract.Backend, restored.AccessMode)
		}
	}
}

func TestAccessAutoCannotSilentlyApproveNativeReviewRequest(t *testing.T) {
	svc, surface, cwd := newReviewSessionService(t)
	surface.PromptOverride.AccessMode = agentproto.AccessModeAutoReview
	startCodexReviewForAutoApprovalTest(t, svc, surface, cwd)
	if surface.ReviewSession.FrozenAccessMode != agentproto.AccessModeAutoReview {
		t.Fatal("review did not freeze auto mode")
	}
	surface.PromptOverride.AccessMode = agentproto.AccessModeFullAccess
	events := svc.ApplyAgentEvent("inst-1", reviewApprovalRequestEvent("thread-review", "turn-review-1", "req-auto", control.RequestSemanticApprovalCommand))
	requireReviewRequestPrompt(t, events, "req-auto")
}
