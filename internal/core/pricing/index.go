package pricing

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/legacyhash"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

type Index struct {
	V        uint8        `json:"v"`
	Warnings []string     `json:"warnings"`
	Sig      string       `json:"sig"`
	SyncedAt string       `json:"synced_at"`
	Entries  []IndexEntry `json:"entries"`
}

type IndexEntry struct {
	Prefix     string           `json:"prefix"`
	Display    string           `json:"display"`
	Name       *string          `json:"name"`
	Tier       uint8            `json:"tier"`
	Plan       *PricePlan       `json:"plan,omitempty"`
	Input      *decimal.Decimal `json:"input"`
	Output     *decimal.Decimal `json:"output"`
	CacheWrite *decimal.Decimal `json:"cache_write"`
	CacheRead  *decimal.Decimal `json:"cache_read"`
}

func (e *IndexEntry) UnmarshalJSON(data []byte) error {
	type alias IndexEntry
	wire := struct {
		*alias
		Prefix  *string         `json:"prefix"`
		Display *string         `json:"display"`
		Tier    *uint8          `json:"tier"`
		Plan    json.RawMessage `json:"plan"`
	}{alias: (*alias)(e)}
	if err := jsonv2.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Prefix == nil || wire.Display == nil || wire.Tier == nil {
		return fmt.Errorf("价格索引条目缺少 prefix、display 或 tier")
	}
	e.Prefix, e.Display, e.Tier = *wire.Prefix, *wire.Display, *wire.Tier
	if len(wire.Plan) != 0 && !isIndexNull(wire.Plan) {
		if err := validateIndexedPlan(wire.Plan); err != nil {
			return err
		}
		if err := jsonv2.Unmarshal(wire.Plan, &e.Plan); err != nil {
			return err
		}
		if e.Plan.Basis != nil {
			switch *e.Plan.Basis {
			case PromptTokens, InputTokens, OutputTokens, TotalTokens:
			default:
				return fmt.Errorf("价格索引计价依据非法: %q", *e.Plan.Basis)
			}
		}
		if e.Plan.Application != nil && *e.Plan.Application != WholeRequest {
			return fmt.Errorf("价格索引计价方式非法: %q", *e.Plan.Application)
		}
	}
	return nil
}

func isIndexNull(data []byte) bool { return bytes.Equal(bytes.TrimSpace(data), []byte("null")) }

// Rust can default missing optional collections and individual prices, but not
// a missing/null rates object. Check the mandatory shape before semantic restore.
func validateIndexedPlan(raw []byte) error {
	type fields = map[string]json.RawMessage
	object := func(raw []byte, required ...string) (fields, error) {
		var f fields
		if err := jsonv2.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		if f == nil {
			return nil, fmt.Errorf("价格索引字段必须是对象")
		}
		for _, name := range required {
			if r, ok := f[name]; !ok || isIndexNull(r) {
				return nil, fmt.Errorf("价格索引计划缺少 %s", name)
			}
		}
		return f, nil
	}
	rates := func(raw []byte) error {
		f, err := object(raw)
		if err != nil {
			return err
		}
		if tier, ok := f["cache_write_tiers"]; ok && !isIndexNull(tier) {
			spec, err := object(tier)
			if err != nil {
				return err
			}
			if spec["five_min"] == nil || spec["one_hour"] == nil {
				return fmt.Errorf("价格索引分档缺少 five_min 或 one_hour")
			}
		}
		return nil
	}
	items := func(f fields, key string, check func([]byte) error) error {
		b, present := f[key]
		if !present {
			return nil
		}
		if isIndexNull(b) {
			return fmt.Errorf("价格索引 %s 必须是数组", key)
		}
		var rows []json.RawMessage
		if err := jsonv2.Unmarshal(b, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			if err := check(row); err != nil {
				return err
			}
		}
		return nil
	}
	segments := func(f fields) error {
		return items(f, "segments", func(row []byte) error {
			s, err := object(row, "min_tokens", "prices")
			if err != nil {
				return err
			}
			return rates(s["prices"])
		})
	}
	plan, err := object(raw, "base")
	if err != nil {
		return err
	}
	if err := rates(plan["base"]); err != nil {
		return err
	}
	if err := segments(plan); err != nil {
		return err
	}
	return items(plan, "schedules", func(row []byte) error {
		s, err := object(row, "prices")
		if err != nil {
			return err
		}
		if err := rates(s["prices"]); err != nil {
			return err
		}
		if err := segments(s); err != nil {
			return err
		}
		return items(s, "periods", func(row []byte) error {
			p, err := object(row, "start_time", "end_time", "prices")
			if err != nil {
				return err
			}
			return rates(p["prices"])
		})
	})
}

func (e IndexEntry) normalizedPlan() PricePlan {
	if e.Plan != nil {
		return *e.Plan
	}
	return PricePlan{Base: PriceRatesFromOptions(e.Input, e.Output, e.CacheWrite, e.CacheRead)}
}

func pricingDigest(body []byte) string { return fmt.Sprintf("%016x", legacyhash.ByteSlice(body)) }

// LoadIndex reads index data for inspection, including valid historical
// versions. Use the version-gated loader to restore production pricing.
func LoadIndex(path string) (*Index, error) {
	return readIndex(path, false)
}

func readCurrentIndex(path string) (*Index, error) {
	return readIndex(path, true)
}

func readIndex(path string, currentOnly bool) (*Index, error) {
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读价格索引失败: %s: %w", path, err)
	}
	var wire struct {
		V        *uint8          `json:"v"`
		Warnings []string        `json:"warnings"`
		Sig      *string         `json:"sig"`
		SyncedAt *string         `json:"synced_at"`
		Entries  json.RawMessage `json:"entries"`
	}
	defaultVersion := uint8(1)
	wire.V = &defaultVersion
	if err := jsonv2.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("价格索引解析失败: %s: %w", path, err)
	}
	if wire.V == nil {
		return nil, fmt.Errorf("价格索引版本不能为空: %s", path)
	}
	// Old disk formats are disposable runtime data. Skip their plans before
	// decoding so obsolete shapes cannot interfere with a source rebuild.
	if currentOnly && *wire.V != IndexVersion {
		return nil, nil
	}
	if wire.Sig == nil || wire.SyncedAt == nil || len(wire.Entries) == 0 {
		return nil, fmt.Errorf("价格索引缺少 sig、synced_at 或 entries: %s", path)
	}
	var entries []IndexEntry
	if err := jsonv2.Unmarshal(wire.Entries, &entries); err != nil {
		return nil, fmt.Errorf("价格索引条目解析失败: %s: %w", path, err)
	}
	if entries == nil {
		return nil, fmt.Errorf("价格索引 entries 必须是数组: %s", path)
	}
	return &Index{V: *wire.V, Warnings: wire.Warnings, Sig: *wire.Sig, SyncedAt: *wire.SyncedAt, Entries: entries}, nil
}

func SaveIndex(path string, index Index) error {
	if index.Warnings == nil {
		index.Warnings = []string{}
	}
	if index.Entries == nil {
		index.Entries = []IndexEntry{}
	}
	body, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return fsutil.AtomicWrite(path, body)
}

func (p *Pricing) toIndex(sig, syncedAt string, warnings []string) Index {
	index := Index{V: IndexVersion, Warnings: warnings, Sig: sig, SyncedAt: syncedAt}
	keys := make([]string, 0, len(p.byPrefix))
	for key := range p.byPrefix {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		for _, e := range p.byPrefix[key] {
			index.Entries = append(index.Entries, IndexEntry{
				Prefix: e.Prefix, Display: e.Display, Name: e.Name, Tier: e.Tier, Plan: &e.Plan,
				Input: e.Plan.Base.Input.direct(), Output: e.Plan.Base.Output.direct(),
				CacheWrite: e.Plan.Base.CacheWrite.direct(), CacheRead: e.Plan.Base.CacheRead.direct(),
			})
		}
	}
	return index
}

func checkedPricingIndex(index *Index) (*Pricing, string) {
	p := New()
	var staleKeys, empty, invalid bool
	for _, e := range index.Entries {
		id := modelid.Parse(e.Display)
		staleKeys = staleKeys || strings.TrimSpace(e.Display) == "" || id.LeafKey() != e.Prefix
		empty = empty || id.IsEmptyKey()
		plan := e.normalizedPlan()
		invalid = invalid || pricePlanInvalid(&plan)
		p.addEntry(Entry{Prefix: e.Prefix, Display: e.Display, Name: e.Name, Tier: e.Tier, Plan: plan})
	}
	switch {
	case staleKeys:
		return nil, "价格索引匹配键与原始名称不一致，按来源重建"
	case empty:
		return nil, "价格索引含归一后为空的模型键条目，按来源重建"
	case invalid:
		return nil, "价格索引含非法单价条目，按来源重建"
	}
	return p, ""
}
