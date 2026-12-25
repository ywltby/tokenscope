package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

const maxPreviewBytes = 32 << 10

// Only the hero's totals cross process boundaries. The checksum binds them
// to the actual database, frozen range and price inputs without serializing
// paths, requests, groups, query IDs or cursors into the file.
type dashboardPreview struct {
	Checksum string          `json:"checksum"`
	Totals   json.RawMessage `json:"totals"`
}

func (r *businessRuntime) previewFile() string {
	return filepath.Join(r.paths.dir, "dashboard-preview.json")
}

func previewChecksum(o report.SummaryOptions, h query.QueryHandle, totals json.RawMessage) (string, error) {
	info, err := fsutil.InspectNoFollow(o.HistoryPath)
	if err != nil {
		return "", err
	}
	// Bump this version for changes to the aggregate or its serialization.
	raw, err := json.Marshal([]any{"dashboard-v2", info.VolumeSerial, info.FileIndex, h.Generation,
		h.PricingRevision, h.Timezone, o.Timezone, o.Agent, o.DisabledApps, o.By, o.Rollups, o.Range, h.Range, totals})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func (r *businessRuntime) showStartupPreview(o report.SummaryOptions, h query.QueryHandle) {
	path := r.previewFile()
	if r.paths.check(path) != nil || r.ctx.Err() != nil {
		return
	}
	info, err := fsutil.InspectNoFollow(path)
	if err != nil || info.IsDir || info.Reparse || info.Size > maxPreviewBytes {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPreviewBytes+1))
	_ = f.Close()
	var preview dashboardPreview
	if err != nil || len(raw) > maxPreviewBytes || json.Unmarshal(raw, &preview) != nil {
		return
	}
	sum, err := previewChecksum(o, h, preview.Totals)
	if err != nil || sum != preview.Checksum {
		return
	}
	var g aggregate.Group
	if json.Unmarshal(preview.Totals, &g) == nil {
		r.business.Dashboard.ShowPreview(g)
	}
}

func (r *businessRuntime) savePreview(o report.SummaryOptions, h query.QueryHandle, g aggregate.Group) {
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	path := r.previewFile()
	if r.ctx.Err() != nil || r.paths.check(path) != nil || r.business.Dashboard.Snapshot().Query.QueryID != h.QueryID {
		return
	}
	totals, err := json.Marshal(g)
	if err != nil || len(totals) > maxPreviewBytes {
		return
	}
	sum, err := previewChecksum(o, h, totals)
	if err != nil {
		return
	}
	raw, err := json.Marshal(dashboardPreview{Checksum: sum, Totals: totals})
	if err != nil || len(raw) > maxPreviewBytes {
		return
	}
	if err := fsutil.AtomicWrite(path, raw); err != nil {
		r.logger.Logger.Warn("保存汇总预览失败", "error", err)
	}
}
