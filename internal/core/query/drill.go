package query

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// RollupRowMeta describes a daily total rather than fabricating individual
// requests or project attribution.
type RollupRowMeta struct {
	Day                      string               `json:"day"`
	SourceTZ                 string               `json:"source_tz"`
	Source                   string               `json:"source"`
	Requests                 uint64               `json:"requests"`
	Label                    string               `json:"label"`
	Models                   []string             `json:"models"`
	CostUSD                  decimal.Decimal      `json:"cost_usd"`
	TotalCostUSD             *decimal.Decimal     `json:"total_cost_usd"`
	SourceCostUSD            *decimal.Decimal     `json:"source_cost_usd"`
	SourceCostState          *string              `json:"source_cost_state"`
	CostDetail               string               `json:"cost_detail"`
	UnknownPricing           bool                 `json:"unknown_pricing"`
	UnknownReason            *string              `json:"unknown_reason"`
	UnknownTokens            model.BigTokenCounts `json:"unknown_tokens"`
	CostPartiallyUnknown     bool                 `json:"cost_partially_unknown"`
	HasEstimatedCost         bool                 `json:"has_estimated_cost"`
	CacheWriteSplitEstimated bool                 `json:"cache_write_split_estimated"`
	CachePriceZeroEstimated  bool                 `json:"cache_price_zero_estimated"`
}

type drillKey struct {
	day, model, sourceTZ string
	app                  model.AgentKind
}

type drillGroup struct {
	key                      drillKey
	source                   string
	requests                 uint64
	tokens                   model.BigTokenCounts
	models                   []string
	sourceCostUSD            decimal.Decimal
	hasSource, missingSource bool
	contributions            []int
}

type drillRow struct {
	drillGroup
	mu           sync.Mutex
	costComputed bool
	cost         drillCost
	costError    string
}

type drillCost struct {
	value                    decimal.Decimal
	unknown                  model.BigTokenCounts
	hasEstimate              bool
	cacheWriteSplitEstimated bool
	cachePriceZeroEstimated  bool
}

// buildDrill freezes identity, order and source facts at session creation.
// Estimation can be expensive and is intentionally absent from this stage.
func (s *Snapshot) buildDrill() error {
	groups := make(map[drillKey]*drillGroup)
	var keys []drillKey
	for i, r := range s.prepared.RollupSelection.Contributions {
		key := drillKey{day: r.Day, model: s.Pricing().StatsModelKey(r.Model), sourceTZ: r.SourceTZ, app: r.App}
		g := groups[key]
		if g == nil {
			g = &drillGroup{key: key, source: r.Source}
			groups[key] = g
			keys = append(keys, key)
		}
		g.contributions = append(g.contributions, i)
		var err error
		g.requests, err = model.CheckedAddU64(g.requests, r.Requests)
		if err != nil {
			return fmt.Errorf("日汇总行请求数累计超出可表示范围: %w", err)
		}
		g.tokens = g.tokens.AddCounts(r.Tokens)
		if !slices.Contains(g.models, r.Model) {
			g.models = append(g.models, r.Model)
		}
		if r.SourceCostUSD == nil {
			g.missingSource = true
			continue
		}
		g.hasSource = true
		g.sourceCostUSD, err = g.sourceCostUSD.CheckedAdd(*r.SourceCostUSD)
		if err != nil {
			return fmt.Errorf("日汇总行来源费用累计超出十进制算术范围: %w", err)
		}
	}
	slices.SortFunc(keys, func(a, b drillKey) int {
		return cmp.Or(cmp.Compare(b.day, a.day), cmp.Compare(a.model, b.model),
			cmp.Compare(a.sourceTZ, b.sourceTZ), cmp.Compare(a.app, b.app))
	})
	s.drill = make([]drillRow, len(keys))
	for i, key := range keys {
		g := groups[key]
		if err := g.sourceCostUSD.ValidateOutputBounds(); err != nil {
			return err
		}
		slices.Sort(g.models)
		s.drill[i].drillGroup = *g
	}
	return nil
}

func (r *drillRow) retainedBytes(n *retained) {
	n.add(len(r.key.day), len(r.key.model), len(r.key.sourceTZ), len(r.source),
		r.tokens.HeapBytes(), r.sourceCostUSD.HeapBytes())
	n.slice(cap(r.contributions), unsafe.Sizeof(int(0)))
	n.slice(cap(r.models), unsafe.Sizeof(""))
	for _, raw := range r.models {
		n.add(len(raw))
	}
}

func (r *drillRow) compute(s *Snapshot) (drillCost, error) {
	var c drillCost
	for _, i := range r.contributions {
		p := aggregate.PriceRollup(s.prepared.RollupSelection.Contributions[i], s.Pricing())
		var err error
		c.value, err = c.value.CheckedAdd(p.CostUSD)
		if err != nil {
			return drillCost{}, fmt.Errorf("日汇总行费用累计超出十进制算术范围: %w", err)
		}
		c.unknown = c.unknown.AddCounts(p.UnknownTokens)
		c.hasEstimate = c.hasEstimate || p.HasEstimatedCost
		c.cacheWriteSplitEstimated = c.cacheWriteSplitEstimated || p.CacheWriteSplitEstimated
		c.cachePriceZeroEstimated = c.cachePriceZeroEstimated || p.CachePriceZeroEstimated
	}
	return c, c.value.ValidateOutputBounds()
}

func (r *drillRow) priced(s *Snapshot) (drillCost, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.costComputed {
		var delta retained
		value, err := r.compute(s)
		var diagnostic string
		if err != nil {
			diagnostic = strings.Clone(err.Error())
			value = drillCost{} // do not retain an uncharged partial estimate
			delta.add(len(diagnostic))
		} else {
			delta.add(value.value.HeapBytes(), value.unknown.HeapBytes())
		}
		n, err := delta.result()
		if err != nil {
			return drillCost{}, err
		}
		if n != 0 {
			if err = s.manager.reserve(s, n); err != nil {
				return drillCost{}, err
			}
		}
		r.cost, r.costError, r.costComputed = value, diagnostic, true
	}
	if r.costError != "" {
		return drillCost{}, errors.New(r.costError)
	}
	return r.cost, nil
}

func (s *Snapshot) rollupRow(i int, dfp string) (EventRow, error) {
	r := &s.drill[i]
	cost, err := r.priced(s)
	if err != nil {
		return EventRow{}, err
	}
	var source, total *decimal.Decimal
	state := "absent"
	if r.hasSource {
		state = "full"
		if r.missingSource {
			state = "partial"
		}
		recorded := r.sourceCostUSD
		source = &recorded
		combined, err := cost.value.CheckedAdd(recorded)
		if err != nil {
			return EventRow{}, fmt.Errorf("日汇总行合并费用超出十进制算术范围: %w", err)
		}
		if err = combined.ValidateOutputBounds(); err != nil {
			return EventRow{}, err
		}
		total = &combined
	} else if cost.hasEstimate {
		total = &cost.value
	}
	hasUnknown := !cost.unknown.Total().IsZero()
	meta := &RollupRowMeta{
		Day: r.key.day, SourceTZ: r.key.sourceTZ, Source: r.source, Requests: r.requests,
		Label: aggregate.ModelLabel(r.key.model, r.models[0], s.Pricing()), Models: slices.Clone(r.models),
		CostUSD: cost.value, TotalCostUSD: copyPointer(total), SourceCostUSD: source, SourceCostState: &state,
		CostDetail: "rollup_only", UnknownPricing: hasUnknown, UnknownTokens: cost.unknown,
		CostPartiallyUnknown: hasUnknown, HasEstimatedCost: cost.hasEstimate,
		CacheWriteSplitEstimated: cost.cacheWriteSplitEstimated, CachePriceZeroEstimated: cost.cachePriceZeroEstimated,
	}
	if hasUnknown {
		reason := "rollup_only"
		meta.UnknownReason = &reason
	}
	position := uint64(i)
	cursor, err := s.cursor(dfp, r.key.day, "", 0, &position)
	if err != nil {
		return EventRow{}, err
	}
	key, err := json.Marshal([4]string{r.key.day, r.key.model, r.key.sourceTZ, r.key.app.String()})
	if err != nil {
		return EventRow{}, err
	}
	row := EventRow{TS: r.key.day, Cursor: cursor, RowID: "rollup:" + string(key),
		Agent: r.key.app, Model: r.key.model, CostUSD: total, Rollup: meta}
	row.setTokens(r.tokens)
	return row, nil
}
