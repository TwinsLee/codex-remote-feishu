package daemon

import (
	"strings"

	"github.com/kxn/codex-remote-feishu/internal/app/daemon/surfaceresume"
	"github.com/kxn/codex-remote-feishu/internal/core/control"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
	"github.com/kxn/codex-remote-feishu/internal/feishuidentity"
)

func surfaceResumeEntryAllowsBackgroundRecovery(entry surfaceresume.Entry) bool {
	return !surfaceResumeEntryIsFeishuGroup(entry)
}

func (a *App) surfaceAllowsDaemonLifecycleNoticeLocked(surface *state.SurfaceConsoleRecord) bool {
	if surface == nil || surface.Abandoning || surfaceIsFeishuGroup(strings.TrimSpace(surfaceIDFromSurface(surface))) {
		return false
	}
	// A materialized chat identity alone is not an attached/resumable target.
	// Keep workspace-only, new-thread-ready and in-flight launch contexts visible.
	if strings.TrimSpace(surface.AttachedInstanceID) != "" ||
		strings.TrimSpace(surface.SelectedThreadID) != "" ||
		strings.TrimSpace(surface.ClaimedWorkspaceKey) != "" ||
		strings.TrimSpace(surface.PreparedThreadCWD) != "" {
		return true
	}
	if pending := surface.PendingHeadless; pending != nil &&
		(strings.TrimSpace(pending.ThreadID) != "" || state.ResolveWorkspaceClaimKey(pending.WorkspaceKey) != "" || strings.TrimSpace(pending.ThreadCWD) != "") {
		return true
	}
	// Startup recovery can still be latent (no live attachment). Explicit detach
	// clears these durable targets, while preserving the chat's identity metadata.
	if store := a.surfaceResumeRuntime.store; store != nil {
		entry, ok := store.Get(strings.TrimSpace(surface.SurfaceSessionID))
		return ok && surfaceResumeEntryNeedsRecovery(entry)
	}
	return false
}

func surfaceResumeEntryAllowsOnDemandRecovery(entry surfaceresume.Entry, action control.Action) bool {
	return surfaceResumeEntryIsFeishuGroup(entry) &&
		action.Kind == control.ActionTextMessage &&
		strings.TrimSpace(action.SurfaceSessionID) == strings.TrimSpace(entry.SurfaceSessionID)
}

func surfaceResumeEntryIsFeishuGroup(entry surfaceresume.Entry) bool {
	return surfaceIsFeishuGroup(strings.TrimSpace(entry.SurfaceSessionID))
}

func surfaceIDFromSurface(surface *state.SurfaceConsoleRecord) string {
	if surface == nil {
		return ""
	}
	return surface.SurfaceSessionID
}

func surfaceIsFeishuGroup(surfaceID string) bool {
	ref, ok := feishuidentity.ParseSurfaceRef(surfaceID)
	return ok && ref.IsChat()
}
