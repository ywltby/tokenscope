// Package opencode projects request facts from protected OpenCode snapshots.
package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	ParseRevision       = "opencode-sqlite-v2"
	MaxEvents           = 200_000
	MaxBytes      int64 = 128 << 20
)

var (
	ErrSchema = errors.New("OpenCode 数据库结构不可用")
	ErrLimit  = errors.New("OpenCode 用量暂存超过预算")
)

type Result struct {
	source.FileParse
	SizeBytes    uint64
	StagedBytes  int64
	Unattributed bool
	Counters     []model.OpenCodeCounter
}

type identity struct{ session, id string }
type record struct {
	identity
	created, updated                             int64
	raw, kind, name, variant, dir, root, cwd     string
	terminal, legacy, invalid, inherited, failed bool
}
type reader struct {
	Result
	path        string
	limit       int
	budget      int64
	messages    map[identity]record
	compression map[string]model.TokenCounts
	projected   map[string]model.TokenCounts
	blocked     map[string]bool
}

func Read(ctx context.Context, path, acceptanceRoot string, remainingEvents int, remainingBytes int64) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := discovery.ValidateDatabasePath(path, acceptanceRoot); err != nil {
		return Result{}, err
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": model.OpenCode.String()}); err != nil {
		return Result{}, err
	}
	r := reader{
		limit: min(remainingEvents, MaxEvents), budget: min(remainingBytes, MaxBytes),
		messages: make(map[identity]record), compression: make(map[string]model.TokenCounts),
		projected: make(map[string]model.TokenCounts), blocked: make(map[string]bool),
	}
	err := sqliteengine.WithProtectedSnapshot(ctx, path, sqliteengine.FreezeOptions{ExactPath: true, AllowLiveWAL: true}, func(s *sqliteengine.Snapshot, info sqliteengine.ProtectedSnapshotInfo) error {
		r.path, r.SizeBytes = info.Key, info.SizeBytes
		return r.project(s)
	})
	if err != nil {
		return Result{}, err
	}
	for _, m := range r.messages {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if err := r.emit(m); err != nil {
			return Result{}, err
		}
	}
	for sid, want := range r.projected {
		if exceeds(want, r.compression[sid]) {
			r.Unattributed = true
			r.blocked[sid] = true
		}
	}
	// The frozen history query subtracts all retained facts, not just the
	// subset still visible in this copy. Never put a counter in Events.
	for i := range r.Counters {
		c := &r.Counters[i]
		if r.blocked[c.SessionID] {
			c.Blocked = true
			r.Unattributed = true
		}
	}
	r.Stats.Events = uint64(len(r.Events))
	slices.SortFunc(r.Events, func(a, b model.UsageEvent) int {
		if n := strings.Compare(a.SessionID, b.SessionID); n != 0 {
			return n
		}
		return strings.Compare(a.RecordID, b.RecordID)
	})
	// A timestamp watermark alone misses same-millisecond edits, late events
	// and requests completed in the WAL. Hash only the selected facts.
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode(r.Stats); err != nil {
		return Result{}, err
	}
	for i := range r.Counters {
		if err := enc.Encode(&r.Counters[i]); err != nil {
			return Result{}, err
		}
	}
	for i := range r.Events {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if err := enc.Encode(&r.Events[i]); err != nil {
			return Result{}, err
		}
	}
	digest := hex.EncodeToString(h.Sum(nil))
	r.ContentSHA256 = &digest
	return r.Result, nil
}

func exceeds(a, b model.TokenCounts) bool {
	return a.Input > b.Input || a.Output > b.Output || a.CacheRead > b.CacheRead || a.CacheWrite > b.CacheWrite
}

func (r *reader) reserve(m record) error {
	r.StagedBytes += int64(896 + len(m.session) + len(m.id) + len(m.name) + len(m.variant) + len(m.dir) + len(m.root) + len(m.cwd) + len(m.raw))
	if r.StagedBytes > r.budget {
		return ErrLimit
	}
	return nil
}

type usage struct {
	Input     *uint64 `json:"input"`
	Output    *uint64 `json:"output"`
	Reasoning *uint64 `json:"reasoning"`
	Cache     struct {
		Read  *uint64 `json:"read"`
		Write *uint64 `json:"write"`
	} `json:"cache"`
	Total *uint64 `json:"total"`
}

func (r *reader) invalidUsage(sid string) {
	r.Stats.BadLines++
	r.blocked[sid] = true
}

func (r *reader) tokens(m record) (model.TokenCounts, bool) {
	var u usage
	if m.raw == "" || m.raw == "null" {
		r.Stats.IgnoredTokenUsageRecord++
		return model.TokenCounts{}, false
	}
	if jsonv2.Unmarshal([]byte(m.raw), &u) != nil || u.Input == nil || u.Output == nil || u.Reasoning == nil || u.Cache.Read == nil || u.Cache.Write == nil {
		r.invalidUsage(m.session)
		return model.TokenCounts{}, false
	}
	c := model.TokenCounts{Input: *u.Input, Output: *u.Output, CacheRead: *u.Cache.Read, CacheWrite: *u.Cache.Write}
	// Old V1 SDKs sometimes already included reasoning in output. Only an
	// exact total disambiguates those rows. Never assign a remainder to output.
	if m.legacy && *u.Reasoning > 0 {
		if u.Total == nil {
			r.blocked[m.session] = true
			r.Unattributed = true
			return model.TokenCounts{}, false
		}
		if n, ok := c.Total().Uint64(); ok && n == *u.Total && c.Output >= *u.Reasoning {
			return c, true
		}
	}
	var err error
	c.Output, err = model.CheckedAddU64(c.Output, *u.Reasoning)
	if err != nil || (model.UsageEvent{InputTokens: c.Input, OutputTokens: c.Output, CacheWriteTokens: c.CacheWrite, CacheReadTokens: c.CacheRead}).ValidateBuckets() != nil {
		r.invalidUsage(m.session)
		return model.TokenCounts{}, false
	}
	if n, _ := c.Total().Uint64(); m.legacy && *u.Reasoning > 0 && n != *u.Total {
		r.blocked[m.session] = true
		r.Unattributed = true
		return model.TokenCounts{}, false
	}
	if c == (model.TokenCounts{}) {
		r.Stats.SkippedZeroUsage++
		return c, false
	}
	return c, true
}

func project(m record) string {
	var t projectpath.ProjectRootTracker
	if dir, ok := projectpath.Normalize(m.dir); ok {
		if root, valid := projectpath.Normalize(m.root); valid && root != "/" && !strings.HasSuffix(root, ":/") {
			t.Observe(root)
		}
		t.Observe(dir)
	}
	if cwd, ok := projectpath.Normalize(m.cwd); ok {
		t.Observe(cwd)
	}
	if root, ok := t.Root(); ok {
		return root
	}
	return model.UnknownProject
}

func validID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func (r *reader) emit(m record) error {
	if m.inherited {
		r.Stats.SkippedSynthetic++
		return nil
	}
	if m.invalid || !validID(m.id) || !validID(m.session) {
		r.invalidUsage(m.session)
		return nil
	}
	if !m.terminal {
		return nil
	}
	ts, err := timeutil.TimestampFromUnixMillis(uint64(m.created))
	if err != nil || m.created <= 0 || m.updated < 0 {
		r.invalidUsage(m.session)
		return nil
	}
	c, ok := r.tokens(m)
	if !ok {
		return nil
	}
	if m.kind == "c:" {
		if _, found := r.compression[m.session]; found {
			sum, err := r.projected[m.session].CheckedAdd(c)
			if err != nil {
				return err
			}
			r.projected[m.session] = sum
			r.Stats.DuplicatesDropped++
			return nil
		}
	}
	if m.kind == "z:" {
		sum, err := r.compression[m.session].CheckedAdd(c)
		if err != nil {
			return err
		}
		r.compression[m.session] = sum
	}
	if len(r.Events) >= r.limit {
		return ErrLimit
	}
	e := model.UsageEvent{Agent: model.OpenCode, TS: ts, SourcePath: r.path, OpenCodeUpdatedMS: m.updated,
		SessionID: m.session, RecordID: m.kind + m.id, Project: project(m), Model: m.name,
		InputTokens: c.Input, OutputTokens: c.Output, CacheReadTokens: c.CacheRead, CacheWriteTokens: c.CacheWrite}
	if !validID(e.Model) {
		e.Model, e.ModelMissing = model.UnknownModel, true
	}
	switch m.variant {
	case "off", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		e.RequestSettings.ReasoningEffort = m.variant
	}
	r.Events = append(r.Events, e)
	return nil
}
