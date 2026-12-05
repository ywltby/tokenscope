// Package openrouter explicitly syncs or loads exact OpenRouter price snapshots.
package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/pricinghttp"
)

const APIURL = "https://openrouter.ai/api/v1/models"
const Endpoint = "/openrouter/api/v1/models"
const SnapshotVersion = 2

type SnapshotOverride struct {
	MinPromptTokens uint64           `json:"min_prompt_tokens"`
	Prompt          *decimal.Decimal `json:"prompt"`
	Completion      *decimal.Decimal `json:"completion"`
	CacheRead       *decimal.Decimal `json:"cache_read"`
	CacheWrite      *decimal.Decimal `json:"cache_write"`
}

type SnapshotEntry struct {
	ID         string             `json:"id"`
	Name       *string            `json:"name"`
	Prompt     *decimal.Decimal   `json:"prompt"`
	Completion *decimal.Decimal   `json:"completion"`
	CacheRead  *decimal.Decimal   `json:"cache_read"`
	CacheWrite *decimal.Decimal   `json:"cache_write"`
	Overrides  []SnapshotOverride `json:"overrides,omitempty"`
}

type SnapshotNameEntry struct {
	ID   string  `json:"id"`
	Name *string `json:"name,omitempty"`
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
	Count       uint64    `json:"count"`
	Path        string    `json:"path"`
	SyncedAt    string    `json:"synced_at"`
	Warnings    []string  `json:"warnings"`
	Diagnostics []Warning `json:"diagnostics,omitempty"`
}

func (s *Snapshot) CatalogEntries() []catalog.Entry {
	if s == nil {
		return nil
	}
	meta := make([]catalog.Entry, 0, len(s.Entries)+len(s.Names))
	add := func(id string, name *string) {
		row := catalog.Entry{ID: id}
		if name != nil {
			row.Name = *name
		}
		meta = append(meta, row)
	}
	for _, row := range s.Entries {
		add(row.ID, row.Name)
	}
	for _, row := range s.Names {
		add(row.ID, row.Name)
	}
	return meta
}

// PerMillion converts without rounding; snapshot values stay in USD/token.
func PerMillion(rate decimal.Decimal) (decimal.Decimal, error) { return rate.CheckedMulPow10(6) }

var storedRateKeys = [...]string{"prompt", "completion", "cache_read", "cache_write"}
var apiRateKeys = [...]string{"prompt", "completion", "input_cache_read", "input_cache_write"}

type rates [4]*decimal.Decimal

func readRates(f jsonFields, keys [4]string, read func(json.RawMessage) (*decimal.Decimal, error)) (r rates, err error) {
	for i, key := range keys {
		r[i], err = read(f[key])
		if err != nil {
			return r, fmt.Errorf("%s: %w", key, err)
		}
	}
	return r, nil
}

func entry(id string, name *string, r rates, overrides []SnapshotOverride) SnapshotEntry {
	return SnapshotEntry{id, name, r[0], r[1], r[2], r[3], overrides}
}

func override(min uint64, r rates) SnapshotOverride {
	return SnapshotOverride{min, r[0], r[1], r[2], r[3]}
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
	for i, raw := range entries {
		f, err := readFields(raw, "id", "name", "prompt", "completion", "cache_read", "cache_write", "overrides")
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		id, err := needString(f, "id")
		if err != nil {
			return nil, err
		}
		name, err := optionalString(f["name"])
		if err != nil {
			return nil, err
		}
		r, err := readRates(f, storedRateKeys, storedPrice)
		if err != nil {
			return nil, err
		}
		fields, err := array(f["overrides"], false)
		if err != nil {
			return nil, err
		}
		var overrides []SnapshotOverride
		for _, raw := range fields {
			group, err := readFields(raw, "min_prompt_tokens", "prompt", "completion", "cache_read", "cache_write")
			if err != nil {
				return nil, err
			}
			min, err := storedUint(group["min_prompt_tokens"], 64)
			if err != nil {
				return nil, err
			}
			rates, err := readRates(group, storedRateKeys, storedPrice)
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, override(min, rates))
		}
		s.Entries = append(s.Entries, entry(id, name, r, overrides))
	}
	for _, raw := range names {
		f, err := readFields(raw, "id", "name")
		if err != nil {
			return nil, err
		}
		id, err := needString(f, "id")
		if err != nil {
			return nil, err
		}
		name, err := optionalString(f["name"])
		if err != nil {
			return nil, err
		}
		s.Names = append(s.Names, SnapshotNameEntry{id, name})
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

func readAPIModel(raw []byte) (string, *string, jsonFields, []jsonFields, error) {
	f, err := readFields(raw, "id", "name", "pricing")
	if err != nil {
		return "", nil, nil, nil, err
	}
	id, err := needString(f, "id")
	if err != nil {
		return "", nil, nil, nil, err
	}
	name, err := optionalString(f["name"])
	if err != nil || isAbsent(f["pricing"]) {
		return id, name, nil, nil, err
	}
	base, err := readFields(f["pricing"], "prompt", "completion", "input_cache_read", "input_cache_write", "overrides")
	if err != nil {
		return id, name, nil, nil, err
	}
	rawOverrides, err := array(base["overrides"], false)
	if err != nil {
		return id, name, base, nil, err
	}
	var overrides []jsonFields
	for _, raw := range rawOverrides {
		group, err := readFields(raw, "min_prompt_tokens", "prompt", "completion", "input_cache_read", "input_cache_write", "utc_start", "utc_end", "utc_days")
		if err != nil {
			return id, name, base, nil, err
		}
		overrides = append(overrides, group)
	}
	return id, name, base, overrides, nil
}

// ParseAPI translates a frozen upstream body without I/O. One malformed
// model is isolated, but a structurally malformed root never replaces a snapshot.
func ParseAPI(raw []byte, syncedAt string) (*Snapshot, SyncReport, error) {
	if !utf8.Valid(raw) {
		return nil, SyncReport{}, errors.New("OpenRouter response is not UTF-8")
	}
	root, err := readFields(raw, "data")
	if err != nil {
		return nil, SyncReport{}, err
	}
	rows, err := array(root["data"], true)
	if err != nil {
		return nil, SyncReport{}, err
	}
	s := &Snapshot{V: SnapshotVersion, SyncedAt: syncedAt, Entries: make([]SnapshotEntry, 0, len(rows))}
	report := SyncReport{SyncedAt: syncedAt, Warnings: []string{}}
	warn := func(category, id, msg string) {
		report.Warnings = append(report.Warnings, msg)
		report.Diagnostics = append(report.Diagnostics, Warning{category, id, "OpenRouter 同步丢弃数据: " + msg, true})
	}
	parsed := 0
	for i, raw := range rows {
		id, name, base, groups, err := readAPIModel(raw)
		if err != nil {
			meta, _ := readFields(raw, "id", "name")
			idMeta, _ := optionalString(meta["id"])
			nameMeta, _ := optionalString(meta["name"])
			label := fmt.Sprintf("#%d", i)
			if idMeta != nil {
				label = *idMeta
				if strings.TrimSpace(*idMeta) != "" && nameMeta != nil && strings.TrimSpace(*nameMeta) != "" {
					s.Names = append(s.Names, SnapshotNameEntry{*idMeta, nameMeta})
				}
			}
			warn("malformed_model", label, fmt.Sprintf("%s: 模型结构无法解析，已跳过（%v）", label, err))
			continue
		}
		parsed++
		var invalid []string
		var baseRates rates
		for j, key := range apiRateKeys {
			value, err := inputPrice(base[key])
			if err != nil {
				invalid = append(invalid, fmt.Sprintf("基础 %s: %v", key, err))
			}
			baseRates[j] = value
		}
		conditional := make([]rates, len(groups))
		for j, group := range groups {
			for k, key := range apiRateKeys {
				value, err := inputPrice(group[key])
				if err != nil {
					invalid = append(invalid, fmt.Sprintf("override(min_prompt_tokens=%s) %s: %v", keyDebug(group["min_prompt_tokens"]), key, err))
				}
				conditional[j][k] = value
			}
		}
		if len(invalid) != 0 {
			if strings.TrimSpace(id) != "" {
				s.Names = append(s.Names, SnapshotNameEntry{id, name})
			}
			warn("invalid_price_rejected", id, fmt.Sprintf("%s: 存在非法单价，整条模型已拒绝（%s）", id, strings.Join(invalid, "; ")))
			continue
		}
		var overrides []SnapshotOverride
		for j, group := range groups {
			if !isAbsent(group["utc_start"]) || !isAbsent(group["utc_end"]) || !isAbsent(group["utc_days"]) {
				warn("override_time_skipped", id, id+": override 已跳过: 含时间条件（utc_start/utc_end/utc_days），暂不支持")
				continue
			}
			min, ok := threshold(group["min_prompt_tokens"])
			if !ok {
				warn("override_invalid_threshold", id, fmt.Sprintf("%s: override 已跳过: min_prompt_tokens 非法或缺失: %s", id, keyDebug(group["min_prompt_tokens"])))
				continue
			}
			overrides = append(overrides, override(min, conditional[j]))
		}
		sort.SliceStable(overrides, func(i, j int) bool { return overrides[i].MinPromptTokens < overrides[j].MinPromptTokens })
		distinct := overrides[:0]
		for _, group := range overrides {
			if len(distinct) != 0 && distinct[len(distinct)-1].MinPromptTokens == group.MinPromptTokens {
				warn("duplicate_override_threshold", id, fmt.Sprintf("%s: 重复 min_prompt_tokens %d，保留首个", id, group.MinPromptTokens))
				continue
			}
			distinct = append(distinct, group)
		}
		s.Entries = append(s.Entries, entry(id, name, baseRates, distinct))
	}
	if parsed == 0 && len(rows) != 0 {
		return nil, SyncReport{}, fmt.Errorf("OpenRouter 响应中没有可解析的模型（%d 个全部结构异常）", len(rows))
	}
	sort.SliceStable(s.Entries, func(i, j int) bool { return s.Entries[i].ID < s.Entries[j].ID })
	seen := make(map[string]bool)
	entries := s.Entries[:0]
	for _, row := range s.Entries {
		if !seen[row.ID] {
			entries = append(entries, row)
			seen[row.ID] = true
		}
	}
	s.Entries = entries
	sort.SliceStable(s.Names, func(i, j int) bool {
		a, b := s.Names[i], s.Names[j]
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		if a.Name == nil || b.Name == nil {
			return a.Name != nil
		}
		return *a.Name < *b.Name
	})
	names := s.Names[:0]
	for _, row := range s.Names {
		if !seen[row.ID] {
			names = append(names, row)
			seen[row.ID] = true
		}
	}
	s.Names = names
	report.Count = uint64(len(s.Entries))
	return s, report, nil
}

func keyDebug(value json.RawMessage) string {
	if isAbsent(value) {
		return "None"
	}
	return "Some(RawValue(" + string(value) + "))"
}

var syncMu sync.Mutex

func Sync(ctx context.Context, path string) (SyncReport, error) {
	endpoint, err := acceptance.PricingURL(APIURL, Endpoint)
	if err != nil {
		return SyncReport{}, err
	}
	return syncAt(ctx, path, endpoint, 30*time.Second, "")
}

func syncAt(ctx context.Context, path, endpoint string, timeout time.Duration, syncedAt string) (SyncReport, error) {
	syncMu.Lock()
	defer syncMu.Unlock()
	if err := acceptance.RecordPath("pricing_fetch", path, map[string]any{"source": "openrouter", "url": endpoint}); err != nil {
		return SyncReport{}, err
	}
	raw, err := pricinghttp.Fetch(ctx, endpoint, timeout, endpoint != APIURL)
	if err != nil {
		return SyncReport{}, fmt.Errorf("请求 OpenRouter 失败: %w", err)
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
