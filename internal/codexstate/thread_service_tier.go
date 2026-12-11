package codexstate

import (
	"bytes"
	"encoding/json"
	"os"

	"github.com/kxn/codex-remote-feishu/internal/core/agentproto"
)

// A status command should not scan an entire conversation while holding the
// daemon's action lock. Codex records settings at the start of a turn and when
// they change, so try a small suffix first and bound the search of older data.
const maxServiceTierRolloutBytes = 4 << 20

func (c *SQLiteThreadCatalog) CodexThreadServiceTier(threadID string) string {
	path, err := c.ThreadRolloutPath(threadID)
	if err != nil || path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	for _, limit := range []int64{128 << 10, maxServiceTierRolloutBytes} {
		length := min(info.Size(), limit)
		offset := info.Size() - length
		tail := make([]byte, length)
		if _, err := file.ReadAt(tail, offset); err != nil {
			return ""
		}
		if offset > 0 {
			end := bytes.IndexByte(tail, '\n')
			if end < 0 {
				continue
			}
			tail = tail[end+1:]
		}
		if tier, found := latestRolloutServiceTier(tail, threadID); found || offset == 0 {
			return tier
		}
	}
	return ""
}

func latestRolloutServiceTier(tail []byte, threadID string) (string, bool) {
	crossedForeignSnapshot := false
	for len(tail) > 0 {
		end := bytes.LastIndexByte(tail, '\n')
		line := tail[end+1:]
		tail = tail[:max(end, 0)]
		if !bytes.Contains(line, []byte(`"thread_settings_applied"`)) {
			continue
		}
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				Type     string `json:"type"`
				ThreadID string `json:"thread_id"`
				Settings *struct {
					Model       string  `json:"model"`
					ServiceTier *string `json:"service_tier"`
				} `json:"thread_settings"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "event_msg" || record.Payload.Type != "thread_settings_applied" {
			continue
		}
		owner := record.Payload.ThreadID
		// Match Codex resume semantics for forks that copied a different
		// thread's settings and for older histories without an owner field.
		if owner != "" && owner != threadID {
			crossedForeignSnapshot = true
			continue
		}
		if owner == "" && crossedForeignSnapshot {
			continue
		}
		settings := record.Payload.Settings
		if settings == nil || settings.Model == "" {
			return "", true
		}
		if settings.ServiceTier == nil {
			// Codex serializes its default tier by omitting this field.
			return "default", true
		}
		return agentproto.NormalizeCodexServiceTier(*settings.ServiceTier), true
	}
	return "", false
}
