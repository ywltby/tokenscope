// Package aggregate groups frozen usage without retaining request rows.
package aggregate

import (
	"encoding/json"

	"errors"
	"fmt"
	"reflect"

	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type GroupBy string

const (
	ByDay     GroupBy = "day"
	ByModel   GroupBy = "model"
	ByProject GroupBy = "project"
	ByAgent   GroupBy = "agent"
)

func (b GroupBy) String() string { return string(b) }

func (b GroupBy) Label() string {
	switch b {
	case ByModel:
		return "模型"
	case ByProject:
		return "项目"
	case ByAgent:
		return "应用"
	default:
		return "日期"
	}
}

func (b GroupBy) valid() bool {
	return b == ByDay || b == ByModel || b == ByProject || b == ByAgent
}

type Group struct {
	// The compatibility footer can have the same key as a real model or
	// project. This in-process marker never appears in exported JSON.
	isTotal                  bool
	SessionBalance           model.BigTokenCounts `json:"session_balance,omitzero"`
	PartialUsage             bool                 `json:"partial_usage,omitempty"`
	Key                      string               `json:"key"`
	Label                    *string              `json:"label,omitempty"`
	Requests                 uint64               `json:"requests"`
	Tokens                   model.BigTokenCounts `json:"tokens"`
	CostUSD                  decimal.Decimal      `json:"cost_usd"`
	UnknownPricing           bool                 `json:"unknown_pricing"`
	CacheWriteSplitEstimated bool                 `json:"cache_write_split_estimated,omitempty"`
	CachePriceZeroEstimated  bool                 `json:"cache_price_zero_estimated,omitempty"`
	UnknownTokens            model.BigTokenCounts `json:"unknown_tokens"`
	UnknownReason            string               `json:"unknown_reason,omitempty"`
	TotalCostUSD             *decimal.Decimal     `json:"total_cost_usd,omitempty"`
	HasEstimatedCost         bool                 `json:"has_estimated_cost,omitempty"`
	CostPartiallyUnknown     bool                 `json:"cost_partially_unknown,omitempty"`
	SourceCostUSD            *decimal.Decimal     `json:"source_cost_usd,omitempty"`
	CostDetail               string               `json:"cost_detail,omitempty"`
	SourceCostState          string               `json:"source_cost_state,omitempty"`
	Agents                   []string             `json:"agents,omitempty"`
}

// UnpricedSources describes only tokens lacking an amount. A source can
// contribute to the group without contributing any unpriced usage.
func (g Group) UnpricedSources() (requests, rollups bool) {
	if bigTokensZero(g.UnknownTokens) || g.UnknownTokens.Total().Cmp(g.SessionBalance.Total()) == 0 {
		return false, false
	}
	switch g.UnknownReason {
	case "mixed":
		return true, true
	case "rollup_only":
		return false, true
	default:
		return true, false
	}
}

func (g *Group) addUnpriced(tokens model.TokenCounts, source string) {
	g.UnknownTokens = g.UnknownTokens.AddCounts(tokens)
	if !tokens.Total().IsZero() {
		g.UnknownPricing = true
		g.UnknownReason = mergeDetail(g.UnknownReason, source)
	}
}

// Keep the detail marker through reduction, then omit the request-only
// defaults from the public result, including JSON round trips.
func (g *Group) omitDetailDefaults() {
	if g.CostDetail == "detail" {
		g.CostDetail = ""
	}
	if g.UnknownReason == "detail" {
		g.UnknownReason = ""
	}
}

type Aggregated struct {
	By     GroupBy `json:"by"`
	Groups []Group `json:"groups"`
	Totals Group   `json:"totals"`
}

// DataGroups returns the real groups of an in-process report. Limiting
// capacity prevents an append by a consumer from overwriting the footer.
func DataGroups(groups []Group) []Group {
	if n := len(groups); n > 0 && groups[n-1].isTotal {
		return groups[: n-1 : n-1]
	}
	return groups
}

func (a Aggregated) DataGroups() []Group { return DataGroups(a.Groups) }

// RestoreFooter restores the private row role on decoded reports without
// changing the JSON shape. Require the entire final row to match the
// independent totals. A model or project with the same name is still data.
func RestoreFooter(rows []Group, totals Group) {
	if n := len(rows); n != 0 && totals.Key != "" && reflect.DeepEqual(rows[n-1], totals) {
		rows[n-1].isTotal = true
	}
}

func (a *Aggregated) UnmarshalJSON(raw []byte) error {
	type wire Aggregated
	var decoded wire
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	RestoreFooter(decoded.Groups, decoded.Totals)
	*a = Aggregated(decoded)
	return nil
}

// Event is the narrow view needed in the streamed history query path.
type Event struct {
	TS               time.Time
	Agent            model.AgentKind
	Model, Project   string
	Tokens           model.TokenCounts
	ModelMissing     bool
	ObservedRequests int64
	SessionUsage     *model.SessionUsage
	PartialUsage     bool
}

type groupState struct {
	group              Group
	representative     string
	haveRepresentative bool
	unknownModel       bool
}

type coveredKey struct {
	day, identity string
	app           model.AgentKind
}

type coveredZone struct {
	tz      *time.Location
	buckets map[coveredKey]*time.Time
}

// State consumes details before the chosen day-level rollups, in the
// report's frozen visitation order. Do not mutate pricing during aggregation.
type State struct {
	by             GroupBy
	tz             *time.Location
	pricing        *pricing.Pricing
	groups         map[string]groupState
	unallocated    model.BigTokenCounts
	sessionBalance model.BigTokenCounts
	agents         []string
	covered        []coveredZone
}

func NewState(by GroupBy, tz *time.Location, p *pricing.Pricing) *State {
	if by == "" {
		by = ByDay
	}
	if tz == nil {
		tz = time.UTC
	}
	if p == nil {
		p = pricing.New()
	}
	return &State{by: by, tz: tz, pricing: p, groups: make(map[string]groupState)}
}

func Aggregate(events []model.UsageEvent, by GroupBy, tz *time.Location, p *pricing.Pricing) (Aggregated, error) {
	return AggregateWithRollups(events, nil, by, tz, p)
}

func AggregateWithRollups(events []model.UsageEvent, rollups []RollupContribution, by GroupBy, tz *time.Location, p *pricing.Pricing) (Aggregated, error) {
	state := NewState(by, tz, p)
	for _, event := range events {
		if err := state.PushEvent(event); err != nil {
			return Aggregated{}, err
		}
	}
	for _, rollup := range rollups {
		if err := state.PushRollup(rollup); err != nil {
			return Aggregated{}, err
		}
	}
	return state.Finish()
}

// SetCoveredDetail records the B buckets for which detail already exists in
// the accepted day rollup. These observations remain visible in drill pages.
func (s *State) SetCoveredDetail(buckets []CoveredBucket) {
	if len(buckets) == 0 {
		return
	}
	zones := make(map[string]int)
	s.covered = nil
	for _, b := range buckets {
		index, ok := zones[b.SourceTZ]
		if !ok {
			tz := sourceLocation(b.SourceTZ)
			if tz == nil {
				continue
			}
			index = len(s.covered)
			zones[b.SourceTZ] = index
			s.covered = append(s.covered, coveredZone{tz: tz, buckets: make(map[coveredKey]*time.Time)})
		}
		var cutoff *time.Time
		if b.Since != nil {
			at := *b.Since
			cutoff = &at
		}
		s.covered[index].buckets[coveredKey{b.Day, b.ModelIdentity, b.App}] = cutoff
	}
}

func (s *State) detailCovered(e Event) bool {
	if e.ModelMissing || len(s.covered) == 0 {
		return false
	}
	identity := s.pricing.CanonicalModelIdentity(e.Model)
	for _, zone := range s.covered {
		key := coveredKey{dateKey(e.TS.In(zone.tz)), identity, e.Agent}
		if cutoff, ok := zone.buckets[key]; ok {
			return cutoff == nil || !e.TS.After(*cutoff)
		}
	}
	return false
}

func (s *State) PushEvent(e model.UsageEvent) error {
	return s.PushPriced(s.PriceEvent(e))
}

// PricedEvent is transient and can be folded into several dimensions of the
// same frozen selection. Discard candidate explanations and per-line costs.
type PricedEvent struct {
	Event
	cost                                              decimal.Decimal
	unknown                                           model.TokenCounts
	covered, priced, complete, estimated, split, zero bool
}

func (s *State) PriceEvent(e model.UsageEvent) PricedEvent {
	return s.price(Event{TS: e.TS, Agent: e.Agent, Model: e.Model, Project: e.Project, Tokens: e.TokenCounts(), ModelMissing: e.ModelMissing, ObservedRequests: e.ObservedRequests, SessionUsage: e.SessionUsage, PartialUsage: e.PartialUsage})
}

func (s *State) price(e Event) PricedEvent {
	v := PricedEvent{Event: e, covered: s.detailCovered(e)}
	if !v.covered && !e.ModelMissing {
		if est := s.pricing.EstimateForAgent(e.Agent, e.Model, e.Tokens, e.TS); est != nil {
			v.priced, v.cost, v.unknown, v.complete = true, est.Cost, est.Unknown, est.Complete
			v.estimated, v.split, v.zero = est.CoversUsedTokens(e.Tokens), est.CacheWriteSplitEstimated, est.CachePriceZeroEstimated
		}
	}
	return v
}

func (s *State) Push(e Event) error { return s.PushPriced(s.price(e)) }

func (s *State) PushPriced(e PricedEvent) error {
	return s.pushPriced(e, uint64(max(1, e.ObservedRequests)))
}

// AddSessionBalance includes only the ledger remainder. Each observed
// request has already contributed its own count on its own date.
func (s *State) AddSessionBalance(e Event, unassigned bool) error {
	if s.by == ByModel && unassigned {
		s.unallocated = s.unallocated.AddCounts(e.Tokens)
		return nil
	}
	return s.pushPriced(s.price(e), 0)
}

func (s *State) pushPriced(e PricedEvent, count uint64) error {
	if !s.by.valid() {
		return fmt.Errorf("未知聚合维度 %q", s.by)
	}
	if e.covered {
		return nil
	}
	// Only the model dimension needs a split. Count each request once,
	// preserving any unassignable remainder exclusively in the grand total.
	if detail := e.SessionUsage; s.by == ByModel && detail != nil && len(detail.Models) > 1 {
		for _, part := range detail.Models {
			item := Event{Agent: e.Agent, TS: e.TS, Project: e.Project, Model: part.Model, ModelMissing: true, ObservedRequests: part.Requests, Tokens: part.Tokens, PartialUsage: part.Partial}
			if err := s.PushPriced(PricedEvent{Event: item}); err != nil {
				return err
			}
		}
		s.unallocated = s.unallocated.AddCounts(detail.Remainder)
		return nil
	}
	var key string
	switch s.by {
	case ByDay:
		key = dateKey(e.TS.In(s.tz))
	case ByModel:
		key = s.pricing.UsageModelKey(e.Agent, e.Model, e.ModelMissing)
	case ByProject:
		key = e.Project
	case ByAgent:
		key = e.Agent.String()
	}
	acc := s.groups[key]
	g := &acc.group
	requests, err := model.CheckedAddU64(g.Requests, count)
	if err != nil {
		return fmt.Errorf("分组 %s 的请求数累计超出可表示范围", key)
	}
	if !e.priced {
		g.addUnpriced(e.Tokens, "detail")
		g.UnknownPricing = true // A missing price applies even to a zero-usage request.
	} else {
		cost, err := checkedCostSum(g.CostUSD, e.cost)
		if err != nil {
			return err
		}
		g.CostUSD = cost
		if !e.complete {
			g.addUnpriced(e.unknown, "detail")
		}
		g.HasEstimatedCost = g.HasEstimatedCost || e.estimated
		g.CacheWriteSplitEstimated = g.CacheWriteSplitEstimated || e.split
		g.CachePriceZeroEstimated = g.CachePriceZeroEstimated || e.zero
	}
	g.Key, g.Requests = key, requests
	g.PartialUsage = g.PartialUsage || s.by == ByModel && e.PartialUsage
	g.Tokens = g.Tokens.AddCounts(e.Tokens)
	g.CostDetail = mergeDetail(g.CostDetail, "detail")
	acc.unknownModel = acc.unknownModel || (e.ModelMissing && !e.Agent.HasModelLabel(e.Model, e.ModelMissing)) || e.Agent.IsUnknownModel(e.Model)
	s.remember(key, acc, e.Model, e.Agent)
	return nil
}

func (s *State) PushRollup(r RollupContribution) error {
	if !s.by.valid() {
		return fmt.Errorf("未知聚合维度 %q", s.by)
	}
	var key string
	switch s.by {
	case ByDay:
		key = r.Day
	case ByModel:
		key = s.pricing.StatsModelKey(r.Model)
	case ByProject:
		key = model.UnknownProject
	case ByAgent:
		key = r.App.String()
	}
	acc := s.groups[key]
	g := &acc.group
	requests, err := model.CheckedAddU64(g.Requests, r.Requests)
	if err != nil {
		return fmt.Errorf("分组 %s 的请求数累计超出可表示范围", key)
	}
	parts := PriceRollup(r, s.pricing)
	cost, err := checkedCostSum(g.CostUSD, parts.CostUSD)
	if err != nil {
		return err
	}
	source, err := addOptionalCost(g.SourceCostUSD, r.SourceCostUSD)
	if err != nil {
		return err
	}
	g.Key, g.Requests = key, requests
	g.Tokens = g.Tokens.AddCounts(r.Tokens)
	g.CostUSD, g.SourceCostUSD = cost, source
	g.addUnpriced(parts.UnknownTokens, "rollup_only")
	g.HasEstimatedCost = g.HasEstimatedCost || parts.HasEstimatedCost
	g.CacheWriteSplitEstimated = g.CacheWriteSplitEstimated || parts.CacheWriteSplitEstimated
	g.CachePriceZeroEstimated = g.CachePriceZeroEstimated || parts.CachePriceZeroEstimated
	g.CostDetail = mergeDetail(g.CostDetail, "rollup_only")
	coverage := "absent"
	if r.SourceCostUSD != nil {
		coverage = "full"
	}
	g.SourceCostState = mergeSourceCoverage(g.SourceCostState, coverage)
	s.remember(key, acc, r.Model, r.App)
	return nil
}

func (s *State) remember(key string, acc groupState, raw string, app model.AgentKind) {
	if s.by == ByModel && (!acc.haveRepresentative || raw < acc.representative) {
		acc.representative, acc.haveRepresentative = raw, true
	}
	groupAgents := acc.group.Agents
	if !slices.Contains(groupAgents, app.String()) {
		acc.group.Agents = append(groupAgents, app.String())
	}
	if !slices.Contains(s.agents, app.String()) {
		s.agents = append(s.agents, app.String())
	}
	s.groups[key] = acc
}

// PriceRollup is also used for the first access calculation of a drill
// row. It never puts an estimate on a row with a recorded source amount.
func PriceRollup(r RollupContribution, p *pricing.Pricing) RollupCostParts {
	if r.SourceCostUSD != nil {
		return RollupCostParts{}
	}
	var day *time.Time
	if parsed, err := timeutil.ParseTimestamp(r.Day + "T00:00:00Z"); err == nil {
		day = &parsed
	}
	if est := p.EstimateRollup(r.Model, r.Tokens, day, sourceLocation(r.SourceTZ)); est != nil {
		out := RollupCostParts{CostUSD: est.Cost, HasEstimatedCost: est.CoversUsedTokens(r.Tokens),
			CacheWriteSplitEstimated: est.CacheWriteSplitEstimated, CachePriceZeroEstimated: est.CachePriceZeroEstimated}
		if !est.Complete {
			out.UnknownTokens = est.Unknown
		}
		return out
	}
	return RollupCostParts{UnknownTokens: r.Tokens}
}

func sourceLocation(name string) *time.Location {
	if name == "" || strings.EqualFold(name, "local") {
		return nil
	}
	loc, _, err := timeutil.ResolveTZ(&name)
	if err != nil {
		return nil
	}
	return loc
}

func dateKey(t time.Time) string {
	y, m, d := t.Date()
	if y < 0 {
		return fmt.Sprintf("-%06d-%02d-%02d", -y, m, d)
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
}

// ModelLabel resolves group labels from trusted model-name evidence and keeps
// the stable representative's original leaf as the final display fallback.
func ModelLabel(key, representative string, p *pricing.Pricing) string {
	if modelid.IsTaggedKey(key) {
		return representative
	}
	if key == "tencent/hy3" {
		return "Hy3"
	}
	if representative == "" {
		representative = key
	}
	if label, ok := p.OwnCatalogNameFor(key); ok {
		return label
	}
	statsKey := p.StatsModelKey(key)
	if _, ok := p.OwnCatalogNameFor(statsKey); !ok {
		var best, label string
		for _, alias := range p.StatsAliasesTo(statsKey) {
			if name, ok := p.OwnCatalogNameFor(alias); ok && (best == "" || alias < best) {
				best, label = alias, name
			}
		}
		if best != "" {
			return label
		}
	}
	if label, ok := p.OwnCatalogNameFor(representative); ok {
		return label
	}
	for _, candidate := range []string{key, representative} {
		if got := p.DisplayNameResolutionFor(candidate); got.HasLabelFor(representative) {
			return got.Name
		}
	}
	return p.FallbackModelLabel(representative)
}

// SetOpenCodeBalance includes only usage with no identifiable request.
// Apply it once, outside cached detail blocks and any pricing calculations.
func (s *State) SetOpenCodeBalance(balance model.BigTokenCounts) {
	s.sessionBalance = balance
	if s.by == ByAgent && !bigTokensZero(balance) {
		key := model.OpenCode.String()
		acc := s.groups[key]
		acc.group.Key = key
		s.remember(key, acc, "", model.OpenCode)
	}
}

func (g *Group) includeBalance(b model.BigTokenCounts) {
	g.SessionBalance = b
	g.Tokens = g.Tokens.Add(b)
	g.UnknownTokens = g.UnknownTokens.Add(b)
	g.UnknownPricing = true
}

func (s *State) Finish() (Aggregated, error) {
	if !s.by.valid() {
		return Aggregated{}, fmt.Errorf("未知聚合维度 %q", s.by)
	}
	keys := make([]string, 0, len(s.groups))
	for key := range s.groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	rows := make([]Group, 0, len(keys)+1)
	totals := Group{Key: "合计"}
	for _, key := range keys {
		acc := s.groups[key]
		g := acc.group
		switch s.by {
		case ByModel:
			label := model.UnknownModel
			if !acc.unknownModel {
				label = ModelLabel(g.Key, acc.representative, s.pricing)
			}
			g.Label = &label
		case ByProject:
			path := strings.TrimRight(g.Key, "/\\")
			label := g.Key
			if path != "" {
				label = path[strings.LastIndexAny(path, "/\\")+1:]
			}
			g.Label = &label
		}
		if s.by == ByAgent && key == model.OpenCode.String() && !bigTokensZero(s.sessionBalance) {
			g.includeBalance(s.sessionBalance)
		}
		if len(s.agents) < 2 {
			g.Agents = nil
		} else {
			g.Agents = slices.Clone(g.Agents)
		}
		if err := finalizeCost(&g); err != nil {
			return Aggregated{}, err
		}
		if err := addGroup(&totals, g); err != nil {
			return Aggregated{}, err
		}
		g.omitDetailDefaults()
		rows = append(rows, g)
	}
	totals.PartialUsage = false
	if !bigTokensZero(s.sessionBalance) {
		if s.by == ByAgent {
			totals.SessionBalance = s.sessionBalance
		} else {
			totals.includeBalance(s.sessionBalance)
		}
	}
	if !bigTokensZero(s.unallocated) {
		totals.Tokens = totals.Tokens.Add(s.unallocated)
		totals.UnknownTokens = totals.UnknownTokens.Add(s.unallocated)
		totals.UnknownReason = mergeDetail(totals.UnknownReason, "detail")
		totals.UnknownPricing = true
	}
	totals.omitDetailDefaults()
	if err := finalizeCost(&totals); err != nil {
		return Aggregated{}, err
	}
	footer := totals
	footer.isTotal = true
	return Aggregated{By: s.by, Groups: append(rows, footer), Totals: totals}, nil
}

func addGroup(total *Group, g Group) error {
	requests, err := model.CheckedAddU64(total.Requests, g.Requests)
	if err != nil {
		return errors.New("总计请求数累计超出可表示范围")
	}
	cost, err := checkedCostSum(total.CostUSD, g.CostUSD)
	if err != nil {
		return err
	}
	source, err := addOptionalCost(total.SourceCostUSD, g.SourceCostUSD)
	if err != nil {
		return err
	}
	total.Requests, total.CostUSD, total.SourceCostUSD = requests, cost, source
	total.Tokens = total.Tokens.Add(g.Tokens)
	total.UnknownTokens = total.UnknownTokens.Add(g.UnknownTokens)
	total.PartialUsage = total.PartialUsage || g.PartialUsage
	total.UnknownPricing = total.UnknownPricing || g.UnknownPricing
	total.HasEstimatedCost = total.HasEstimatedCost || g.HasEstimatedCost
	total.CacheWriteSplitEstimated = total.CacheWriteSplitEstimated || g.CacheWriteSplitEstimated
	total.CachePriceZeroEstimated = total.CachePriceZeroEstimated || g.CachePriceZeroEstimated
	total.UnknownReason = mergeDetail(total.UnknownReason, g.UnknownReason)
	total.CostDetail = mergeDetail(total.CostDetail, g.CostDetail)
	total.SourceCostState = mergeSourceCoverage(total.SourceCostState, g.SourceCostState)
	for _, app := range g.Agents {
		if !slices.Contains(total.Agents, app) {
			total.Agents = append(total.Agents, app)
		}
	}
	return nil
}

func checkedCostSum(a, b decimal.Decimal) (decimal.Decimal, error) {
	out, err := a.CheckedAdd(b)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("费用累计超出十进制算术范围: %w", err)
	}
	return out, nil
}

func addOptionalCost(a, b *decimal.Decimal) (*decimal.Decimal, error) {
	if b == nil {
		return a, nil
	}
	var zero decimal.Decimal
	if a == nil {
		a = &zero
	}
	out, err := checkedCostSum(*a, *b)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func finalizeCost(g *Group) error {
	if err := g.CostUSD.ValidateOutputBounds(); err != nil {
		return err
	}
	if g.SourceCostUSD != nil {
		if err := g.SourceCostUSD.ValidateOutputBounds(); err != nil {
			return err
		}
		total, err := checkedCostSum(g.CostUSD, *g.SourceCostUSD)
		if err != nil {
			return err
		}
		if err := total.ValidateOutputBounds(); err != nil {
			return err
		}
		g.TotalCostUSD = &total
	} else if g.HasEstimatedCost {
		estimated := g.CostUSD
		g.TotalCostUSD = &estimated
	}
	g.CostPartiallyUnknown = !bigTokensZero(g.UnknownTokens)
	return nil
}

func mergeDetail(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	default:
		return "mixed"
	}
}

func mergeSourceCoverage(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	default:
		return "partial"
	}
}

func bigTokensZero(t model.BigTokenCounts) bool {
	return t.Input.IsZero() && t.Output.IsZero() && t.CacheRead.IsZero() && t.CacheWrite.IsZero()
}
