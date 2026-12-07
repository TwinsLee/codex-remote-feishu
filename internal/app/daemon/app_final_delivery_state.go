package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/adapter/feishu"
	"github.com/kxn/codex-remote-feishu/internal/atomicfile"
	"github.com/kxn/codex-remote-feishu/internal/core/render"
)

const (
	finalDeliveryFileName      = "feishu-final-deliveries.json"
	finalDeliveryRetryWindow   = 50 * time.Minute
	finalDeliveryRetention     = 24 * time.Hour
	maxFinalDeliveryRecords    = 256
	maxFinalDeliveryTombstones = 2048
	maxFinalDeliveryBytes      = 32 << 20
)

type finalDeliveryRoute struct {
	ThreadID    string `json:"threadID"`
	Workspace   string `json:"workspace,omitempty"`
	Backend     string `json:"backend,omitempty"`
	ProductMode string `json:"productMode,omitempty"`
	ProfileID   string `json:"profileID,omitempty"`
	RouteMode   string `json:"routeMode,omitempty"`
	ChatID      string `json:"chatID,omitempty"`
	ActorID     string `json:"actorID,omitempty"`
}

type finalDeliveryPart struct {
	UUID      string               `json:"uuid"`
	Message   feishu.FrozenMessage `json:"message"`
	MessageID string               `json:"messageID,omitempty"`
}

// This is an output receipt, never an executable Event or agent Command.
// Route is the original surface choice; Block may belong to a review branch.
type finalDeliveryRecord struct {
	ID                 string              `json:"id"`
	GatewayID          string              `json:"gatewayID"`
	AppID              string              `json:"appID"`
	IdentityGeneration uint64              `json:"identityGeneration"`
	SurfaceID          string              `json:"surfaceID"`
	ReceiveID          string              `json:"receiveID"`
	ReceiveIDType      string              `json:"receiveIDType"`
	ReplyToMessageID   string              `json:"replyToMessageID,omitempty"`
	SourceMessageID    string              `json:"sourceMessageID,omitempty"`
	FailureNoticeKey   string              `json:"failureNoticeKey,omitempty"`
	LifecycleID        string              `json:"lifecycleID"`
	Route              finalDeliveryRoute  `json:"route"`
	Block              render.Block        `json:"block"`
	Parts              []finalDeliveryPart `json:"parts"`
	CreatedAt          time.Time           `json:"createdAt"`
	ExpiresAt          time.Time           `json:"expiresAt"`
	FirstAttemptAt     time.Time           `json:"firstAttemptAt,omitempty"`
	LastAttemptAt      time.Time           `json:"lastAttemptAt,omitempty"`
	NextAttemptAt      time.Time           `json:"nextAttemptAt,omitempty"`
	Attempts           int                 `json:"attempts"`
	Stopped            string              `json:"stopped,omitempty"`
}

func (r finalDeliveryRecord) complete() bool {
	if len(r.Parts) == 0 {
		return false
	}
	for _, p := range r.Parts {
		if p.MessageID == "" {
			return false
		}
	}
	return true
}

type finalDeliveryRuntime struct {
	path      string
	loaded    bool
	loadErr   error
	records   map[string]finalDeliveryRecord
	inflight  map[string]context.CancelFunc
	deadlines map[string]time.Time
	previews  map[string]finalDeliveryPreviewFollowup
}

func (a *App) loadFinalDeliveriesLocked() error {
	r := &a.finalDeliveries
	if r.loaded && r.loadErr == nil {
		return nil
	}
	r.loaded = true
	r.loadErr = nil
	r.path = filepath.Join(a.headlessRuntime.Paths.StateDir, finalDeliveryFileName)
	r.records = map[string]finalDeliveryRecord{}
	r.inflight = map[string]context.CancelFunc{}
	r.deadlines = map[string]time.Time{}
	r.previews = map[string]finalDeliveryPreviewFollowup{}
	raw, err := os.ReadFile(r.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err == nil && len(raw) > maxFinalDeliveryBytes {
		err = fmt.Errorf("final delivery state exceeds size limit")
	}
	if err == nil {
		var disk struct {
			Version int                            `json:"version"`
			Records map[string]finalDeliveryRecord `json:"records"`
		}
		err = json.Unmarshal(raw, &disk)
		if err == nil && disk.Version != 1 {
			err = fmt.Errorf("unsupported final delivery state version %d", disk.Version)
		}
		if err == nil {
			for id, record := range disk.Records {
				if id != record.ID || record.GatewayID == "" || record.AppID == "" || record.SurfaceID == "" || len(record.Parts) == 0 || record.CreatedAt.IsZero() || record.ExpiresAt.IsZero() || record.ExpiresAt.After(record.CreatedAt.Add(finalDeliveryRetryWindow)) {
					err = fmt.Errorf("invalid final delivery receipt")
					break
				}
			}
			if err == nil && disk.Records != nil {
				r.records = disk.Records
			}
		}
	}
	if err != nil {
		r.loadErr = fmt.Errorf("load final delivery state: %w", err)
		return r.loadErr
	}
	now := time.Now()
	for id, record := range r.records {
		remaining := record.ExpiresAt.Sub(now.Round(0))
		if remaining > finalDeliveryRetryWindow {
			remaining = finalDeliveryRetryWindow
		}
		r.deadlines[id] = now.Add(remaining)
	}
	return nil
}

// Commit to disk before publishing the new in-memory state. A failed ACK write
// leaves the old UUID pending, allowing the server's idempotency check to recover.
func (a *App) saveFinalDeliveryLocked(record finalDeliveryRecord) error {
	r := &a.finalDeliveries
	if r.loadErr != nil {
		return r.loadErr
	}
	records := make(map[string]finalDeliveryRecord, len(r.records)+1)
	now := time.Now().UTC()
	for id, existing := range r.records {
		if now.Sub(existing.CreatedAt) < finalDeliveryRetention || r.inflight[id] != nil {
			records[id] = existing
		}
	}
	records[record.ID] = record
	var closed []string
	pending := 0
	for id, entry := range records {
		if entry.complete() || entry.Stopped != "" || !now.Before(entry.ExpiresAt) {
			if !entry.complete() && entry.Stopped == "" {
				entry.Stopped = "retry_window_expired"
			}
			{
				entry.Parts = append([]finalDeliveryPart(nil), entry.Parts...)
				for i := range entry.Parts {
					entry.Parts[i].Message.Content = ""
				}
			}
			records[id] = entry
			closed = append(closed, id)
		} else {
			pending++
		}
	}
	if pending > maxFinalDeliveryRecords {
		return fmt.Errorf("final delivery receipt capacity reached")
	}
	sort.Slice(closed, func(i, j int) bool { return records[closed[i]].CreatedAt.Before(records[closed[j]].CreatedAt) })
	remove := len(closed) - maxFinalDeliveryTombstones
	for _, id := range closed {
		if remove <= 0 {
			break
		}
		if r.inflight[id] != nil {
			continue
		}
		delete(records, id)
		remove--
	}
	disk := struct {
		Version int                            `json:"version"`
		Records map[string]finalDeliveryRecord `json:"records"`
	}{1, records}
	raw, err := json.Marshal(disk)
	if err != nil {
		return err
	}
	if len(raw) > maxFinalDeliveryBytes {
		return fmt.Errorf("final delivery receipt size limit reached")
	}
	if err = os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	if err = atomicfile.Write(r.path, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("persist final delivery receipt: %w", err)
	}
	r.records = records
	for id := range r.deadlines {
		if _, ok := records[id]; !ok {
			delete(r.deadlines, id)
		}
	}
	for id := range r.previews {
		if entry, ok := records[id]; !ok || entry.Stopped != "" {
			delete(r.previews, id)
		}
	}
	return nil
}

func (a *App) stopFinalDeliveryWorkersLocked() {
	for _, cancel := range a.finalDeliveries.inflight {
		cancel()
	}
}
