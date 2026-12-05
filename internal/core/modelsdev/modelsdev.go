// Package modelsdev explicitly syncs or loads exact models.dev price snapshots.
package modelsdev

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/pricinghttp"
)

const APIURL = "https://models.dev/api.json"
const Endpoint = "/modelsdev/api.json"
const SnapshotVersion = 4

type SnapshotSegment struct {
	Label        *string          `json:"label,omitempty"`
	MinTokens    uint64           `json:"min_tokens"`
	MaxTokens    *uint64          `json:"max_tokens,omitempty"`
	Input        *decimal.Decimal `json:"input"`
	Output       *decimal.Decimal `json:"output"`
	CacheRead    *decimal.Decimal `json:"cache_read"`
	CacheWrite   *decimal.Decimal `json:"cache_write"`
	CacheWrite5m *decimal.Decimal `json:"cache_write_5m,omitempty"`
	CacheWrite1h *decimal.Decimal `json:"cache_write_1h,omitempty"`
}

type SnapshotEntry struct {
	ID               string            `json:"id"`
	Name             *string           `json:"name"`
	CanonicalModelID *string           `json:"canonical_model_id,omitempty"`
	Input            *decimal.Decimal  `json:"input"`
	Output           *decimal.Decimal  `json:"output"`
	CacheRead        *decimal.Decimal  `json:"cache_read"`
	CacheWrite       *decimal.Decimal  `json:"cache_write"`
	CacheWrite5m     *decimal.Decimal  `json:"cache_write_5m,omitempty"`
	CacheWrite1h     *decimal.Decimal  `json:"cache_write_1h,omitempty"`
	Segments         []SnapshotSegment `json:"segments,omitempty"`
}

type SnapshotNameEntry struct {
	ID               string  `json:"id"`
	Name             *string `json:"name,omitempty"`
	CanonicalModelID *string `json:"canonical_model_id,omitempty"`
}

type Snapshot struct {
	V        uint8               `json:"v"`
	SyncedAt string              `json:"synced_at"`
	Entries  []SnapshotEntry     `json:"entries"`
	Names    []SnapshotNameEntry `json:"names,omitempty"`
}

type Warning struct {
	Category   string `json:"category"`
	Model      string `json:"model"`
	Detail     string `json:"detail"`
	ForSummary bool   `json:"for_summary"`
}

type SyncReport struct {
	Count    uint64    `json:"count"`
	Path     string    `json:"path"`
	SyncedAt string    `json:"synced_at"`
	Warnings []Warning `json:"warnings,omitempty"`
}

func (s *Snapshot) CatalogEntries() []catalog.Entry {
	if s == nil {
		return nil
	}
	meta := make([]catalog.Entry, 0, len(s.Entries)+len(s.Names))
	add := func(id string, name, canonical *string) {
		row := catalog.Entry{ID: id}
		if name != nil {
			row.Name = *name
		}
		if canonical != nil {
			row.CanonicalID = *canonical
		}
		meta = append(meta, row)
	}
	for _, row := range s.Entries {
		add(row.ID, row.Name, row.CanonicalModelID)
	}
	for _, row := range s.Names {
		add(row.ID, row.Name, row.CanonicalModelID)
	}
	return meta
}

var ratesKeys = [...]string{"input", "output", "cache_read", "cache_write", "cache_write_5m", "cache_write_1h"}

type rates [6]*decimal.Decimal

func readRates(f jsonFields, read func(json.RawMessage) (*decimal.Decimal, error)) (r rates, err error) {
	for i, key := range ratesKeys {
		r[i], err = read(f[key])
		if err != nil {
			return r, fmt.Errorf("%s: %w", key, err)
		}
	}
	return r, nil
}

func entry(id string, name, canonical *string, r rates, segments []SnapshotSegment) SnapshotEntry {
	return SnapshotEntry{id, name, canonical, r[0], r[1], r[2], r[3], r[4], r[5], segments}
}

func segment(label *string, min uint64, max *uint64, r rates) SnapshotSegment {
	return SnapshotSegment{label, min, max, r[0], r[1], r[2], r[3], r[4], r[5]}
}

func metadata(f jsonFields) (name, canonical *string, err error) {
	if name, err = optionalString(f["name"]); err != nil {
		return nil, nil, err
	}
	v := f["canonical_model_id"]
	if !isAbsent(v) && v[0] == '"' {
		canonical, err = optionalString(v)
	} else if !isAbsent(v) {
		// The field is evidence only. Other valid JSON kinds are not IDs.
		var value any
		if !jsontext.Value(v).IsValid(jsontext.AllowDuplicateNames(true)) || json.Unmarshal(v, &value) != nil {
			err = errors.New("invalid canonical model metadata")
		}
	}
	return name, canonical, err
}

func ParseSnapshot(raw []byte) (*Snapshot, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("snapshot is not UTF-8")
	}
	_, entries, names, v, stamp, err := snapshotArray(raw)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{V: v, SyncedAt: stamp, Entries: make([]SnapshotEntry, 0, len(entries))}
	for _, raw := range entries {
		f, err := readFields(raw, "id", "name", "canonical_model_id", "input", "output", "cache_read", "cache_write", "cache_write_5m", "cache_write_1h", "segments")
		if err != nil {
			return nil, err
		}
		id, err := needString(f, "id")
		if err != nil {
			return nil, err
		}
		name, canonical, err := metadata(f)
		if err != nil {
			return nil, err
		}
		r, err := readRates(f, storedPrice)
		if err != nil {
			return nil, err
		}
		rawSegments, err := array(f["segments"], false)
		if err != nil {
			return nil, err
		}
		var segments []SnapshotSegment
		for _, raw := range rawSegments {
			f, err := readFields(raw, "label", "min_tokens", "max_tokens", "input", "output", "cache_read", "cache_write", "cache_write_5m", "cache_write_1h")
			if err != nil {
				return nil, err
			}
			label, err := optionalString(f["label"])
			if err != nil {
				return nil, err
			}
			minTokens, err := storedUint(f["min_tokens"], 64)
			if err != nil {
				return nil, err
			}
			var max *uint64
			if !isAbsent(f["max_tokens"]) {
				v, err := storedUint(f["max_tokens"], 64)
				if err != nil {
					return nil, err
				}
				max = &v
			}
			r, err := readRates(f, storedPrice)
			if err != nil {
				return nil, err
			}
			segments = append(segments, segment(label, minTokens, max, r))
		}
		if v < 2 {
			for _, i := range []int{2, 3} {
				if r[i] != nil && r[i].IsZero() {
					r[i] = nil
				}
			}
		}
		if v < 4 {
			name = nil
		}
		s.Entries = append(s.Entries, entry(id, name, canonical, r, segments))
	}
	for _, row := range names {
		f, err := readFields(row, "id", "name", "canonical_model_id")
		if err != nil {
			return nil, err
		}
		id, err := needString(f, "id")
		if err != nil {
			return nil, err
		}
		name, canonical, err := metadata(f)
		if err != nil {
			return nil, err
		}
		if v < 4 {
			name = nil
		}
		s.Names = append(s.Names, SnapshotNameEntry{id, name, canonical})
	}
	if v < 2 {
		s.V = 2
	}
	return s, nil
}

func LoadSnapshot(path string) (*Snapshot, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseSnapshot(raw)
}

// An upstream map has arbitrary, case-sensitive model/provider keys. As with
// BTreeMap deserialization a repeated key uses the last value.
func readMap(raw json.RawMessage, optional bool) (map[string]json.RawMessage, error) {
	if len(raw) == 0 && optional {
		return nil, nil
	}
	var out map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &out) != nil {
		return nil, errors.New("expected a model JSON map")
	}
	return out, nil
}

func sorted(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

type tier struct {
	kind  string
	size  json.RawMessage
	rates jsonFields
}

func readCost(raw json.RawMessage) (jsonFields, []tier, jsonFields, error) {
	base, err := readFields(raw, "input", "output", "cache_read", "cache_write", "cache_write_5m", "cache_write_1h", "tiers", "context_over_200k")
	if err != nil {
		return nil, nil, nil, err
	}
	rawTiers, err := array(base["tiers"], false)
	if err != nil {
		return nil, nil, nil, err
	}
	var tiers []tier
	for _, t := range rawTiers {
		row, err := readFields(t, "input", "output", "cache_read", "cache_write", "cache_write_5m", "cache_write_1h", "tier")
		if err != nil {
			return nil, nil, nil, err
		}
		desc, err := readFields(row["tier"], "type", "size")
		if err != nil {
			return nil, nil, nil, err
		}
		kind, err := needString(desc, "type")
		if err != nil {
			return nil, nil, nil, err
		}
		tiers = append(tiers, tier{kind, desc["size"], row})
	}
	var over jsonFields
	if !isAbsent(base["context_over_200k"]) {
		over, err = readFields(base["context_over_200k"], ratesKeys[:]...)
	}
	return base, tiers, over, err
}

func convertTiers(tiers []tier, over jsonFields) ([]SnapshotSegment, []Warning, error) {
	type sizedTier struct {
		min    uint64
		fields jsonFields
	}
	var warnings []Warning
	warn := func(category, detail string, summary bool) {
		warnings = append(warnings, Warning{Category: category, Detail: detail, ForSummary: summary})
	}
	var sized []sizedTier
	for _, row := range tiers {
		if row.kind != "context" {
			warn("non_context_tier", fmt.Sprintf("忽略非 context 类型 tier（type=%s）", row.kind), true)
			continue
		}
		size, ok := threshold(row.size)
		if !ok || size == math.MaxUint64 {
			text := "缺失"
			if !isAbsent(row.size) {
				text = string(row.size)
			}
			warn("invalid_tier_size", fmt.Sprintf("tier size 非法（%s），该档跳过", text), true)
			continue
		}
		sized = append(sized, sizedTier{size + 1, row.rates})
	}
	sort.SliceStable(sized, func(i, j int) bool { return sized[i].min < sized[j].min })
	type pricedTier struct {
		min uint64
		r   rates
	}
	var priced []pricedTier
	for _, row := range sized {
		if len(priced) != 0 && priced[len(priced)-1].min == row.min {
			warn("duplicate_tier_size", fmt.Sprintf("重复 tier size %d，保留首个", row.min-1), true)
			continue
		}
		r, err := readRates(row.fields, inputPrice)
		if err != nil {
			return nil, nil, fmt.Errorf("tier size %d %w", row.min-1, err)
		}
		priced = append(priced, pricedTier{row.min, r})
	}
	if over != nil {
		if len(priced) == 0 {
			r, err := readRates(over, inputPrice)
			if err != nil {
				return nil, nil, fmt.Errorf("context_over_200k %w", err)
			}
			priced = append(priced, pricedTier{200001, r})
		} else if !has200kTier(priced, func(x pricedTier) uint64 { return x.min }) {
			r, err := readRates(over, inputPrice)
			if err == nil && acceptsGivenRates(r, priced[0].r) {
				warn("over200k_compatible", "context_over_200k 为兼容旧客户端的重复字段（单价与最小分界档一致），按 tiers 计价", false)
			} else {
				warn("over200k_conflict", "context_over_200k 与 tiers 冲突，优先 tiers", true)
			}
		}
	}
	var segments []SnapshotSegment
	for i, row := range priced {
		label := ">" + strconv.FormatUint(row.min-1, 10)
		var max *uint64
		if i+1 < len(priced) {
			next := priced[i+1].min
			max = &next
		}
		segments = append(segments, segment(&label, row.min, max, row.r))
	}
	return segments, warnings, nil
}

func has200kTier[T any](rows []T, minimum func(T) uint64) bool {
	for _, row := range rows {
		if minimum(row) == 200001 {
			return true
		}
	}
	return false
}

func acceptsGivenRates(given, existing rates) bool {
	for i, row := range given {
		if row != nil && (existing[i] == nil || row.Cmp(*existing[i]) != 0) {
			return false
		}
	}
	return true
}

// ParseAPI keeps the models.dev USD/million-token prices separate from
// name-only metadata and never falls back to a provider's display name.
func ParseAPI(raw []byte, syncedAt string) (*Snapshot, SyncReport, error) {
	if !utf8.Valid(raw) {
		return nil, SyncReport{}, errors.New("models.dev response is not UTF-8")
	}
	all, err := readMap(bytes.Trim(raw, " \t\r\n"), false)
	if err != nil {
		return nil, SyncReport{}, err
	}
	s := &Snapshot{V: SnapshotVersion, SyncedAt: syncedAt, Entries: []SnapshotEntry{}}
	report := SyncReport{SyncedAt: syncedAt}
	for _, provider := range sorted(all) {
		f, err := readFields(all[provider], "name", "models")
		if err != nil {
			return nil, SyncReport{}, err
		}
		if _, err := optionalString(f["name"]); err != nil {
			return nil, SyncReport{}, err
		}
		models, err := readMap(f["models"], true)
		if err != nil {
			return nil, SyncReport{}, err
		}
		for _, model := range sorted(models) {
			id := provider + "/" + model
			f, err := readFields(models[model], "name", "cost", "canonical_model_id")
			if err != nil {
				return nil, SyncReport{}, err
			}
			name, canonical, err := metadata(f)
			if err != nil {
				return nil, SyncReport{}, err
			}
			if isAbsent(f["cost"]) {
				s.Names = append(s.Names, SnapshotNameEntry{id, name, canonical})
				continue
			}
			base, tiers, over, err := readCost(f["cost"])
			if err != nil {
				return nil, SyncReport{}, err
			}
			r, err := readRates(base, inputPrice)
			var segments []SnapshotSegment
			var warnings []Warning
			if err == nil {
				segments, warnings, err = convertTiers(tiers, over)
			}
			if err != nil {
				report.Warnings = append(report.Warnings, Warning{"invalid_price_rejected", id, fmt.Sprintf("models.dev %s: 存在非法单价，整条模型已拒绝（%v）", id, err), true})
				s.Names = append(s.Names, SnapshotNameEntry{id, name, canonical})
				continue
			}
			for _, warning := range warnings {
				warning.Model = id
				warning.Detail = fmt.Sprintf("models.dev %s: %s", id, warning.Detail)
				report.Warnings = append(report.Warnings, warning)
			}
			s.Entries = append(s.Entries, entry(id, name, canonical, r, segments))
		}
	}
	// Provider or model IDs may themselves contain '/', so two distinct
	// input map paths can still form the same full ID.
	sort.SliceStable(s.Entries, func(i, j int) bool { return s.Entries[i].ID < s.Entries[j].ID })
	sort.SliceStable(s.Names, func(i, j int) bool { return s.Names[i].ID < s.Names[j].ID })
	entries := s.Entries[:0]
	names := s.Names[:0]
	for _, row := range s.Entries {
		if len(entries) == 0 || entries[len(entries)-1].ID != row.ID {
			entries = append(entries, row)
		}
	}
	for _, row := range s.Names {
		if len(names) == 0 || names[len(names)-1].ID != row.ID {
			names = append(names, row)
		}
	}
	s.Entries, s.Names = entries, names
	report.Count = uint64(len(entries))
	return s, report, nil
}

var syncMu sync.Mutex

func Sync(ctx context.Context, path string) (SyncReport, error) {
	endpoint, err := acceptance.PricingURL(APIURL, Endpoint)
	if err != nil {
		return SyncReport{}, err
	}
	return syncAt(ctx, path, endpoint, 60*time.Second, "")
}

func syncAt(ctx context.Context, path, endpoint string, timeout time.Duration, syncedAt string) (SyncReport, error) {
	syncMu.Lock()
	defer syncMu.Unlock()
	if err := acceptance.RecordPath("pricing_fetch", path, map[string]any{"source": "modelsdev", "url": endpoint}); err != nil {
		return SyncReport{}, err
	}
	raw, err := pricinghttp.Fetch(ctx, endpoint, timeout, endpoint != APIURL)
	if err != nil {
		return SyncReport{}, fmt.Errorf("请求 models.dev 失败: %w", err)
	}
	return publish(path, raw, syncedAt)
}

func SyncWithBody(path string, raw []byte, syncedAt string) (SyncReport, error) {
	syncMu.Lock()
	defer syncMu.Unlock()
	return publish(path, raw, syncedAt)
}

func publish(path string, raw []byte, syncedAt string) (SyncReport, error) {
	if syncedAt == "" {
		stamp, err := pricinghttp.SnapshotTimestamp(time.Now())
		if err != nil {
			return SyncReport{}, err
		}
		syncedAt = stamp
	}
	s, report, err := ParseAPI(raw, syncedAt)
	if err != nil {
		return SyncReport{}, err
	}
	var body bytes.Buffer
	if err := writeSnapshotJSON(&body, s); err != nil {
		return SyncReport{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return SyncReport{}, err
	}
	if err := fsutil.AtomicWrite(path, bytes.TrimSuffix(body.Bytes(), []byte("\n"))); err != nil {
		return SyncReport{}, err
	}
	report.Path = path
	return report, nil
}
