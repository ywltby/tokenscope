package pricing

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
)

// SourcePaths names local, offline inputs. An empty path disables that layer.
type SourcePaths struct{ External, ModelsDev, OpenRouter string }

type SourceHealth string

const (
	SourceNotConfigured SourceHealth = "none"
	SourceNotFound      SourceHealth = "missing"
	SourceOK            SourceHealth = "ok"
	SourceReadFailed    SourceHealth = "failed"
)

type SourceState struct {
	Health SourceHealth
	Reason string
}

type LoadOutcome struct {
	Pricing                                   *Pricing
	Diagnostics                               []string
	ExternalHealth, ModelsDevHealth, ORHealth SourceState
	Cacheable, CacheHit                       bool
	Signature                                 string
	RawModelsDevCount, RawOpenRouterCount     int
	ModelsDevSyncedAt                         string
	ModelsDevSyncStamp, OpenRouterSyncStamp   *string
}

func (o LoadOutcome) ReadFailureWarnings() []string {
	var out []string
	for _, s := range []struct {
		name  string
		state SourceState
	}{{"外置价格文件", o.ExternalHealth}, {"models.dev 快照", o.ModelsDevHealth}, {"OpenRouter 快照", o.ORHealth}} {
		if s.state.Health == SourceReadFailed {
			out = append(out, fmt.Sprintf("%s读取失败，该层本次不可用（恢复可读后将自动重新加载；原因: %s）", s.name, s.state.Reason))
		}
	}
	return out
}

func (o LoadOutcome) Warnings() []string { return append(o.ReadFailureWarnings(), o.Diagnostics...) }

func (o LoadOutcome) clone() LoadOutcome {
	o.Diagnostics = slices.Clone(o.Diagnostics)
	o.ModelsDevSyncStamp = cloneViewPointer(o.ModelsDevSyncStamp)
	o.OpenRouterSyncStamp = cloneViewPointer(o.OpenRouterSyncStamp)
	return o
}

type sourceRead struct {
	path, token string
	state       SourceState
	body        []byte
}

func (s sourceRead) availability() catalog.SnapshotAvailability {
	switch s.state.Health {
	case SourceOK:
		return catalog.Available
	case SourceReadFailed:
		return catalog.LoadFailed
	default:
		return catalog.NotSynced
	}
}

type sourceReads struct{ external, modelsDev, openRouter sourceRead }

func readPriceSource(path string, readFile func(string) ([]byte, error)) sourceRead {
	if path == "" {
		return sourceRead{token: "-:none", state: SourceState{Health: SourceNotConfigured}}
	}
	body, err := readFile(path)
	if os.IsNotExist(err) {
		return sourceRead{path: path, token: path + ":missing", state: SourceState{Health: SourceNotFound}}
	}
	if err == nil && utf8.Valid(body) {
		return sourceRead{path: path, token: path + ":sha:" + pricingDigest(body), state: SourceState{Health: SourceOK}, body: body}
	}
	reason := path + "（内容不是合法 UTF-8）"
	if err != nil {
		reason = fmt.Sprintf("%s（%v）", path, err)
	}
	return sourceRead{path: path, token: path + ":failed:" + reason, state: SourceState{Health: SourceReadFailed, Reason: reason}}
}

func readPriceSources(paths SourcePaths, readFile func(string) ([]byte, error)) sourceReads {
	return sourceReads{readPriceSource(paths.External, readFile), readPriceSource(paths.ModelsDev, readFile), readPriceSource(paths.OpenRouter, readFile)}
}

func (r sourceReads) outcome(p *Pricing) LoadOutcome {
	return LoadOutcome{
		Pricing: p, ExternalHealth: r.external.state, ModelsDevHealth: r.modelsDev.state, ORHealth: r.openRouter.state,
		Cacheable: r.external.state.Health != SourceReadFailed && r.modelsDev.state.Health != SourceReadFailed && r.openRouter.state.Health != SourceReadFailed,
		Signature: fmt.Sprintf("rules:%d|%s|%s|%s", IndexVersion, r.external.token, r.modelsDev.token, r.openRouter.token),
	}
}

func Load(paths SourcePaths) LoadOutcome { return buildPrices(readPriceSources(paths, os.ReadFile)) }

// Loader owns an in-memory index for one collection service. Fresh source
// bytes are read before a cache lookup so transient failures never masquerade
// as successful hits or overwrite a healthy cache.
type Loader struct {
	mu   sync.Mutex
	last *LoadOutcome
}

func (l *Loader) LoadCached(paths SourcePaths, indexPath string) LoadOutcome {
	return l.loadCached(paths, indexPath, os.ReadFile)
}

func (l *Loader) loadCached(paths SourcePaths, indexPath string, readFile func(string) ([]byte, error)) LoadOutcome {
	reads := readPriceSources(paths, readFile)
	meta := reads.outcome(nil)
	if !meta.Cacheable {
		return buildPrices(reads)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last != nil && l.last.Signature == meta.Signature {
		out := l.last.clone()
		out.CacheHit = true
		return out
	}
	var rebuildNote string
	if indexPath != "" {
		if index, err := readCurrentIndex(indexPath); err == nil && index != nil && index.Sig == meta.Signature {
			p, note := checkedPricingIndex(index)
			rebuildNote = note
			if p != nil {
				meta.Pricing, meta.Diagnostics, meta.CacheHit = p, index.Warnings, true
				readSnapshotMetadata(reads, &meta, false)
				l.last = &meta
				return meta.clone()
			}
		}
	}
	out := buildPrices(reads)
	if indexPath != "" {
		stamp := time.Now().UTC().Format(time.RFC3339Nano) + "[UTC]"
		err := SaveIndex(indexPath, out.Pricing.toIndex(out.Signature, stamp, out.Diagnostics))
		if rebuildNote != "" {
			out.Diagnostics = append([]string{rebuildNote}, out.Diagnostics...)
		}
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("价格索引写入失败（不影响统计）: %v", err))
		}
	}
	l.last = &out
	return out.clone()
}

func buildPrices(reads sourceReads) LoadOutcome {
	out := reads.outcome(New())
	readSnapshotMetadata(reads, &out, true)
	if reads.external.state.Health == SourceOK {
		entries, policies, warnings, err := ParseExternal(reads.external.body)
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("外置价格文件解析失败，该层已忽略: %s（%v）", reads.external.path, err))
			return out
		}
		out.Diagnostics = append(out.Diagnostics, warnings...)
		for _, e := range entries {
			out.Pricing.addEntry(e)
		}
		out.Diagnostics = append(out.Diagnostics, applyModelPolicies(out.Pricing, policies)...)
	}
	return out
}

func readSnapshotMetadata(reads sourceReads, o *LoadOutcome, admit bool) {
	mdNames := catalog.Snapshot{Availability: reads.modelsDev.availability()}
	orNames := catalog.Snapshot{Availability: reads.openRouter.availability()}
	if reads.modelsDev.state.Health == SourceOK {
		if snap, err := modelsdev.ParseSnapshot(reads.modelsDev.body); err != nil {
			mdNames.Availability = catalog.LoadFailed
			if admit {
				o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("models.dev 快照解析失败，该层已忽略: %s（%v）", reads.modelsDev.path, err))
			}
		} else {
			o.RawModelsDevCount, o.ModelsDevSyncedAt = len(snap.Entries), snap.SyncedAt
			stamp := snap.SyncedAt
			o.ModelsDevSyncStamp = &stamp
			mdNames.Entries = snap.CatalogEntries()
			stats := make([]modelid.StatsRelation, 0, len(snap.Entries))
			for _, e := range snap.Entries {
				var canonical string
				if e.CanonicalModelID != nil && !catalog.RedirectsOfficialID(e.ID, *e.CanonicalModelID) {
					canonical = *e.CanonicalModelID
				}
				stats = append(stats, modelid.StatsRelation{ID: e.ID, CanonicalModelID: canonical})
				if admit {
					admitModelsDev(o, e)
				}
			}
			o.Pricing.stats = modelid.NewStatsGrouping(stats)
		}
	}
	if reads.openRouter.state.Health == SourceOK {
		if snap, err := openrouter.ParseSnapshot(reads.openRouter.body); err != nil {
			orNames.Availability = catalog.LoadFailed
			if admit {
				o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("OpenRouter 快照解析失败，该层已忽略: %s（%v）", reads.openRouter.path, err))
			}
		} else {
			o.RawOpenRouterCount = len(snap.Entries)
			stamp := snap.SyncedAt
			o.OpenRouterSyncStamp = &stamp
			orNames.Entries = snap.CatalogEntries()
			if admit {
				for _, e := range snap.Entries {
					admitOpenRouter(o, e)
				}
			}
		}
	}
	o.Pricing.catalog = catalog.FromSnapshots(mdNames, orNames)
	var trusted []string
	for _, entries := range o.Pricing.byPrefix {
		for _, e := range entries {
			if e.Tier == TierModelsDev {
				trusted = append(trusted, e.Display)
			}
		}
	}
	o.Pricing.coverage = modelid.NewCoverageIdentity(trusted)
}

func promptPlan(base PriceRates, segments []PriceSegment) PricePlan {
	b, a := PromptTokens, WholeRequest
	return PricePlan{Basis: &b, Application: &a, Base: base, Segments: segments}
}

func admitModelsDev(o *LoadOutcome, e modelsdev.SnapshotEntry) {
	provider, _, namespaced := strings.Cut(e.ID, "/")
	if !namespaced {
		provider = ""
	}
	base := PriceRatesFromOptions(e.Input, e.Output, e.CacheWrite, e.CacheRead)
	base.CacheWriteTiers = DeriveAnthropicTiers(provider, e.Input, e.CacheWrite, e.CacheWrite5m, e.CacheWrite1h)
	var segments []PriceSegment
	for _, s := range e.Segments {
		rates := PriceRatesFromOptions(s.Input, s.Output, s.CacheWrite, s.CacheRead)
		if namespaced {
			rates.CacheWriteTiers = DeriveAnthropicTiers(provider, s.Input, s.CacheWrite, s.CacheWrite5m, s.CacheWrite1h)
		}
		segments = append(segments, PriceSegment{Label: s.Label, MinTokens: s.MinTokens, MaxTokens: s.MaxTokens, Prices: rates})
	}
	plan := promptPlan(base, segments)
	if pricePlanInvalid(&plan) {
		o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("models.dev 条目 %s 存在非法单价（含缓存写分档价；须为有限非负），该条目已拒绝", e.ID))
		return
	}
	if err := ValidatePricePlan(&plan); err != nil {
		o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("models.dev 条目 %s 分段规则非法（%v），仅保留基础价", e.ID, err))
		plan.Segments = nil
	}
	admitOnline(o, "models.dev", e.ID, e.Name, plan, TierModelsDev)
}

func perMillion(v *decimal.Decimal) *decimal.Decimal {
	if v == nil {
		return nil
	}
	x, err := v.CheckedMulPow10(6)
	if err != nil {
		return nil
	}
	return &x
}

func admitOpenRouter(o *LoadOutcome, e openrouter.SnapshotEntry) {
	base := PriceRatesFromOptions(perMillion(e.Prompt), perMillion(e.Completion), perMillion(e.CacheWrite), perMillion(e.CacheRead))
	if provider, _, _ := strings.Cut(e.ID, "/"); provider == "anthropic" && strings.Contains(e.ID, "/") {
		base.CacheWriteTiers = DeriveAnthropicTiers(provider, base.Input.direct(), base.CacheWrite.direct(), nil, nil)
	}
	var segments []PriceSegment
	for i, row := range e.Overrides {
		label := fmt.Sprintf("≥%d", row.MinPromptTokens)
		seg := PriceSegment{Label: &label, MinTokens: row.MinPromptTokens,
			Prices: PriceRatesFromOptions(perMillion(row.Prompt), perMillion(row.Completion), perMillion(row.CacheWrite), perMillion(row.CacheRead))}
		if i+1 < len(e.Overrides) {
			max := e.Overrides[i+1].MinPromptTokens
			seg.MaxTokens = &max
		}
		segments = append(segments, seg)
	}
	plan := promptPlan(base, segments)
	if pricePlanInvalid(&plan) {
		o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("OpenRouter 条目 %s 存在非法单价（须为有限非负），该条目已拒绝", e.ID))
		return
	}
	admitOnline(o, "OpenRouter", e.ID, e.Name, plan, TierOpenRouter)
}

func admitOnline(o *LoadOutcome, source, raw string, name *string, plan PricePlan, tier uint8) {
	id := modelid.Parse(raw)
	if id.IsEmptyKey() {
		o.Diagnostics = append(o.Diagnostics, fmt.Sprintf("%s 条目 %s 的模型标识归一后为空，已拒绝", source, raw))
		return
	}
	o.Pricing.addEntry(Entry{Display: raw, Prefix: id.LeafKey(), Name: name, Plan: plan, Tier: tier})
}

func applyModelPolicies(p *Pricing, policies []ModelPolicy) []string {
	var warnings []string
	for _, pol := range policies {
		switch {
		case pol.CacheRead == nil:
			warnings = append(warnings, fmt.Sprintf("外置 model_policy %q: 未声明 cache_read，策略已忽略", pol.Prefix))
			continue
		case *pol.CacheRead != "same_as_input":
			warnings = append(warnings, fmt.Sprintf("外置 model_policy %q: 不支持的 cache_read 值 %q（仅支持 \"same_as_input\"），策略已忽略", pol.Prefix, *pol.CacheRead))
			continue
		}
		var hit bool
		for _, e := range p.byPrefix[modelid.Parse(pol.Prefix).LeafKey()] {
			if pol.Channel != nil {
				channel, _, ok := strings.Cut(e.Display, "/")
				if !ok || channel != *pol.Channel {
					continue
				}
			}
			if pol.Source != nil && tierName(e.Tier) != *pol.Source {
				continue
			}
			hit = true
			if e.Plan.Base.CacheRead.IsUnknown() {
				e.Plan.Base.CacheRead = RateSpec{Kind: RateSameAsInput}
			}
		}
		if !hit {
			warnings = append(warnings, fmt.Sprintf("外置 model_policy %q: 没有命中任何候选（模型未收录或 channel/source 限定过严），未生成价格", pol.Prefix))
		}
	}
	return warnings
}
