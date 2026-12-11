package orchestrator

import (
	"strings"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
	"github.com/kxn/codex-remote-feishu/internal/core/eventcontract"
	execprogress "github.com/kxn/codex-remote-feishu/internal/core/orchestrator/execprogress"
	"github.com/kxn/codex-remote-feishu/internal/core/state"
)

const modelReconnectProgressID = "codex-model-reconnect"

func (s *Service) projectModelReconnectProgress(instanceID string, notice agentproto.ProtocolNotice) []eventcontract.Event {
	// Only the still-active remote turn owns this progress; late/helper notices
	// must not fall back to the currently selected thread or a pending new turn.
	binding := s.activeRemoteBinding(instanceID, notice.TurnID)
	if notice.ThreadID == "" || notice.TurnID == "" || binding == nil || binding.TurnID != notice.TurnID || binding.ThreadID != notice.ThreadID {
		return nil
	}
	surface := s.root.Surfaces[binding.SurfaceSessionID]
	if surface == nil || state.NormalizeSurfaceVerbosity(surface.Verbosity) == state.SurfaceVerbosityQuiet {
		return nil
	}
	progress := s.ensureExecCommandProgress(surface, instanceID, notice.ThreadID, notice.TurnID)
	summary := "正在重连模型 · " + notice.Summary
	if notice.Kind == "model_capacity_retry" {
		summary = "模型满载，正在等待重试"
		if notice.RetryAtUnixMs > 0 {
			now := s.now()
			retryAt := time.UnixMilli(notice.RetryAtUnixMs).In(now.Location())
			layout := "15:04:05"
			if retryAt.Year() != now.Year() || retryAt.YearDay() != now.YearDay() {
				layout = "01-02 15:04:05"
			}
			summary = "模型满载，预计 " + retryAt.Format(layout) + " 重试"
		}
	}
	for _, entry := range progress.Entries {
		if entry.ItemID == modelReconnectProgressID && entry.Status == "running" && entry.Summary == summary {
			return nil
		}
	}
	execprogress.UpsertEntry(progress, state.ExecCommandProgressEntryRecord{
		ItemID:  modelReconnectProgressID,
		Kind:    "model_reconnect",
		Label:   "模型连接",
		Summary: summary,
		Status:  "running",
	})
	return s.emitExecCommandProgress(surface, progress, notice.ThreadID, notice.TurnID, false)
}

func (s *Service) finishModelReconnectProgress(instanceID string, event agentproto.Event) []eventcontract.Event {
	summary := ""
	switch event.Kind {
	case agentproto.EventTurnCompleted:
		summary = "本轮已结束"
	case agentproto.EventTurnPlanUpdated:
		summary = "已收到模型输出"
	case agentproto.EventItemStarted, agentproto.EventItemDelta, agentproto.EventItemCompleted:
		switch strings.TrimSpace(event.ItemKind) {
		case "agent_message", "reasoning_summary", "reasoning_content", "plan":
			if event.Kind != agentproto.EventItemDelta || strings.TrimSpace(event.Delta) != "" {
				summary = "已收到模型输出"
			}
		}
	}
	if summary == "" {
		return nil
	}
	return s.closeModelReconnectProgress(instanceID, event.ThreadID, event.TurnID, summary)
}

func (s *Service) closeModelReconnectProgress(instanceID, threadID, turnID, summary string) []eventcontract.Event {
	surface := s.turnSurface(instanceID, threadID, turnID)
	progress := activeExecCommandProgress(surface, instanceID, threadID, turnID)
	if progress == nil {
		return nil
	}
	for i := range progress.Entries {
		entry := &progress.Entries[i]
		if entry.ItemID == modelReconnectProgressID && entry.Status == "running" {
			entry.Summary = summary
			entry.Status = "completed"
			return s.emitExecCommandProgress(surface, progress, threadID, turnID, false)
		}
	}
	return nil
}
