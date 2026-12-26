package query

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func (r RangeView) MarshalJSON() ([]byte, error) {
	if r.Granularity == "day" {
		return json.Marshal(struct {
			Granularity string  `json:"granularity"`
			From        *string `json:"from"`
			To          *string `json:"to"`
		}{r.Granularity, r.From, r.To})
	}
	return json.Marshal(struct {
		Granularity string `json:"granularity"`
		StartLocal  string `json:"start_local"`
		EndLocal    string `json:"end_local"`
		Start       string `json:"start"`
		End         string `json:"end"`
	}{r.Granularity, r.StartLocal, r.EndLocal, r.Start, r.End})
}

func (s *Snapshot) RangeView() *RangeView {
	return NewRangeView(s.Range())
}

// NewRangeView describes already frozen boundaries, including the end of a
// rolling range. It never consults the system clock.
func NewRangeView(r timeutil.QueryRange) *RangeView {
	switch r.Kind() {
	case timeutil.RangeDay:
		from, to := r.DateBounds()
		view := &RangeView{Granularity: "day"}
		if from != "" {
			view.From = &from
		}
		if to != "" {
			view.To = &to
		}
		return view
	case timeutil.RangeInstant:
		startLocal, endLocal, start, end, _ := r.InstantDisplay()
		return &RangeView{
			Granularity: "instant", StartLocal: startLocal, EndLocal: endLocal,
			Start: timeutil.FormatTimestampUTC(start), End: timeutil.FormatTimestampUTC(end),
		}
	default:
		return nil
	}
}

func (s *Snapshot) AsOfText() string {
	at := s.AsOf().In(s.Timezone())
	name := s.Timezone().String()
	dateTime := civilDate(at) + at.Format("T15:04:05.999999999")
	if strings.EqualFold(s.TZLabel(), "Etc/Unknown") || s.TZLabel() == "local" && s.Timezone() == time.UTC {
		return dateTime + "Z[Etc/Unknown]"
	}
	_, seconds := at.Zone()
	sign := '+'
	if seconds < 0 {
		sign, seconds = '-', -seconds
	}
	minutes := (seconds + 30) / 60
	offset := fmt.Sprintf("%c%02d:%02d", sign, minutes/60, minutes%60)
	if name == "local" {
		name = offset
	}
	return dateTime + offset + "[" + name + "]"
}

func (s *Snapshot) Warnings() []string {
	return append([]string{}, s.prepared.Warnings...)
}

func (s *Snapshot) handle() QueryHandle {
	return QueryHandle{QueryID: s.id, Generation: s.generation, PricingRevision: s.PricingRevision(),
		Timezone: s.TZLabel(), AsOf: s.AsOfText(), Range: s.RangeView()}
}

type EventFilter struct {
	Model, Project, Day *string
	Limit               *int
	Before              *string
}

type EventList struct {
	// ModelKey lets a restored drill use the current summary label even
	// when its saved filter predates a new grouping rule.
	ModelKey             string                `json:"-"`
	QueryID              string                `json:"query_id"`
	PricingRevision      string                `json:"pricing_revision"`
	Rows                 []EventRow            `json:"rows"`
	Total                uint64                `json:"total"`
	Warnings             []string              `json:"warnings"`
	ModelFilterMigration *ModelFilterMigration `json:"model_filter_migration,omitempty"`
}

type ModelFilterMigration struct {
	From string  `json:"from"`
	To   *string `json:"to"`
}

type EventRow struct {
	TS                string                 `json:"ts"`
	RecordID          string                 `json:"record_id"`
	Cursor            string                 `json:"cursor"`
	RowID             string                 `json:"row_id"`
	Agent             model.AgentKind        `json:"agent"`
	Model             string                 `json:"model"`
	ModelMissing      bool                   `json:"model_missing,omitempty"`
	ObservedRequests  int64                  `json:"observed_requests,omitempty"`
	RequestUsage      []model.SessionRequest `json:"request_usage,omitempty"`
	SessionTotal      *model.TokenCounts     `json:"session_total,omitempty"`
	PartialUsage      bool                   `json:"partial_usage,omitempty"`
	CWDEvidence       string                 `json:"cwd_evidence,omitempty"`
	SessionID         string                 `json:"session_id"`
	Project           string                 `json:"project"`
	SessionInitialCWD *string                `json:"session_initial_cwd"`
	EventCWD          *string                `json:"event_cwd"`
	Input             bigint.BigUint         `json:"input"`
	Output            bigint.BigUint         `json:"output"`
	CacheWrite        bigint.BigUint         `json:"cache_write"`
	CacheRead         bigint.BigUint         `json:"cache_read"`
	CacheWrite5m      *bigint.BigUint        `json:"cache_write_5m,omitempty"`
	CacheWrite1h      *bigint.BigUint        `json:"cache_write_1h,omitempty"`
	CostUSD           *decimal.Decimal       `json:"cost_usd"`
	CostBreakdown     *EventCostBreakdown    `json:"cost_breakdown"`
	Rollup            *RollupRowMeta         `json:"rollup,omitempty"`
	CoveredByRollup   *string                `json:"covered_by_rollup,omitempty"`
}

type EventCostBreakdown struct {
	Matched                  *pricing.MatchedCandidate `json:"matched"`
	Basis                    *pricing.PricingBasis     `json:"basis"`
	BasisValue               bigint.BigUint            `json:"basis_value"`
	SegmentLabel             *string                   `json:"segment_label"`
	Lines                    []EventCostLine           `json:"lines"`
	CostUSD                  decimal.Decimal           `json:"cost_usd"`
	Unknown                  model.TokenCounts         `json:"unknown"`
	Complete                 bool                      `json:"complete"`
	ExcludedCandidateWarning *string                   `json:"excluded_candidate_warning"`
	CacheWriteSplitEstimated bool                      `json:"cache_write_split_estimated,omitzero"`
	CachePriceZeroEstimated  bool                      `json:"cache_price_zero_estimated,omitzero"`
}

type EventCostLine struct {
	Kind      pricing.CostLineKind `json:"kind"`
	Tokens    bigint.BigUint       `json:"tokens"`
	UnitPrice *decimal.Decimal     `json:"unit_price"`
	Subtotal  decimal.Decimal      `json:"subtotal"`
	Priced    bool                 `json:"priced"`
	RateKind  pricing.RateKind     `json:"rate_kind"`
	Overflow  bool                 `json:"overflow"`
}

type pageCursor struct {
	Version     uint8   `json:"v"`
	QueryID     string  `json:"qid"`
	Main        string  `json:"mfp"`
	Drill       string  `json:"dfp"`
	TS          string  `json:"ts"`
	RecordID    string  `json:"rid"`
	Sequence    uint64  `json:"seq"`
	Kind        string  `json:"kind,omitempty"`
	RollupIndex *uint64 `json:"ridx,omitempty"`
}

const cursorVersion = 2

func (s *Snapshot) cursor(drill, ts, recordID string, seq uint64, rollupIndex *uint64) (string, error) {
	c := pageCursor{Version: cursorVersion, QueryID: s.id, Main: s.prepared.MainFingerprint, Drill: drill,
		TS: ts, RecordID: recordID, Sequence: seq, RollupIndex: rollupIndex}
	if rollupIndex != nil {
		c.Kind = "rollup"
	}
	b, err := json.Marshal(c)
	return string(b), err
}

func (s *Snapshot) locate(raw, drill string) (int, error) {
	var c struct {
		Version     *uint8         `json:"v"`
		QueryID     *string        `json:"qid"`
		Main        *string        `json:"mfp"`
		Drill       *string        `json:"dfp"`
		TS          *string        `json:"ts"`
		RecordID    *string        `json:"rid"`
		Sequence    *uint64        `json:"seq"`
		Kind        jsontext.Value `json:"kind"`
		RollupIndex *uint64        `json:"ridx"`
	}
	if err := json.Unmarshal([]byte(raw), &c, json.RejectUnknownMembers(true)); err != nil {
		return 0, fmt.Errorf("游标格式非法: %w", err)
	}
	if c.Version == nil || c.QueryID == nil || c.Main == nil || c.Drill == nil || c.TS == nil ||
		c.RecordID == nil || c.Sequence == nil {
		return 0, errors.New("游标格式非法: 缺少必要字段")
	}
	kind := "event"
	if len(c.Kind) != 0 {
		if err := json.Unmarshal(c.Kind, &kind); err != nil || (kind != "event" && kind != "rollup") || string(c.Kind) == "null" {
			return 0, errors.New("游标格式非法: 行段类型无效")
		}
	}
	switch {
	case *c.Version != cursorVersion:
		return 0, expired("游标版本已更新，请刷新重试")
	case *c.QueryID != s.id:
		return 0, expired("游标属于其他查询会话，请刷新重试")
	case *c.Main != s.prepared.MainFingerprint:
		return 0, expired("主筛选已变化，请刷新重试")
	case *c.Drill != drill:
		return 0, expired("明细筛选已变化，请刷新重试")
	}
	if kind == "rollup" {
		if c.RollupIndex == nil {
			return 0, errors.New("游标缺少日汇总行位置，请刷新重试")
		}
		if *c.RollupIndex < uint64(len(s.drill)) {
			return len(s.rows) + int(*c.RollupIndex), nil
		}
	} else {
		ts, err := timeutil.ParseTimestamp(*c.TS)
		if err != nil {
			return 0, errors.New("游标时间戳非法")
		}
		// The fixed event sort uses these same keys. It also lets deep pages
		// locate their cursor without visiting the event bodies.
		i, ok := slices.BinarySearchFunc(s.rows, rowIndex{
			QueryRow: history.QueryRow{TS: ts, RecordID: *c.RecordID}, sequence: *c.Sequence,
		}, compareRows)
		if ok {
			return i, nil
		}
	}
	return 0, errors.New("游标位置在当前查询中不存在，请刷新重试")
}

func compareRows(a, b rowIndex) int {
	if c := b.TS.Compare(a.TS); c != 0 {
		return c
	}
	if a.RecordID < b.RecordID {
		return 1
	}
	if a.RecordID > b.RecordID {
		return -1
	}
	if a.sequence < b.sequence {
		return -1
	}
	if a.sequence > b.sequence {
		return 1
	}
	return 0
}

func drillFingerprint(filter EventFilter, modelKey *string) string {
	part := func(value *string) string {
		if value == nil {
			return "None"
		}
		return "Some(" + strconv.Quote(*value) + ")"
	}
	return "model=" + part(modelKey) + "|project=" + part(filter.Project) + "|day=" + part(filter.Day)
}

func (m *Manager) Events(ctx context.Context, id string, filter EventFilter) (out EventList, err error) {
	err = m.WithSnapshot(id, func(s *Snapshot) error {
		out, err = s.events(ctx, filter)
		return err
	})
	return out, err
}

func (m *Manager) EventsWithLegacyModel(ctx context.Context, id string, filter EventFilter) (out EventList, err error) {
	if filter.Model == nil {
		return out, errors.New("旧模型下钻迁移缺少模型键")
	}
	if filter.Before != nil {
		return out, errors.New("旧模型下钻只允许在首页迁移，不能复用旧游标")
	}
	err = m.WithSnapshot(id, func(s *Snapshot) error {
		old := *filter.Model
		oldKey := modelid.IdentityKey(old)
		var target *string
		ambiguous := false
		visit := func(raw string) {
			if modelid.IsTaggedKey(raw) {
				return
			}
			k := s.Pricing().StatsModelKey(raw)
			if k == oldKey || s.Pricing().CanonicalModelIdentity(raw) == oldKey || modelid.IdentityKey(raw) == oldKey {
				if target != nil && *target != k {
					ambiguous = true
				} else {
					target = &k
				}
			}
		}
		if err := s.prepared.Read.ForEachQueryModelIdentity(ctx, s.prepared.apps(), visit); err != nil {
			return err
		}
		rollups, err := s.prepared.Read.DailyRollups(ctx, s.prepared.apps())
		if err != nil {
			return err
		}
		for _, rollup := range rollups {
			visit(rollup.Model)
		}
		if ambiguous {
			target = nil
		}
		filter.Model = target
		out, err = s.events(ctx, filter)
		if err == nil {
			out.ModelFilterMigration = &ModelFilterMigration{From: old, To: target}
		}
		return err
	})
	return out, err
}

func (s *Snapshot) events(ctx context.Context, filter EventFilter) (EventList, error) {
	if !s.indexReady() {
		if filter.Day == nil && filter.Project == nil && filter.Model == nil &&
			(filter.Limit == nil || *filter.Limit >= 0 && *filter.Limit <= pageBatch) {
			if page, ok, err := s.earlyPage(ctx, filter); ok {
				return page, err
			}
		}
		if err := s.ensureIndex(ctx); err != nil {
			return EventList{}, err
		}
	}
	out := EventList{QueryID: s.id, PricingRevision: s.PricingRevision(), Warnings: s.Warnings()}
	var modelKey *string
	if filter.Model != nil {
		key := *filter.Model
		if !modelid.IsTaggedKey(key) {
			key = s.Pricing().StatsModelKey(key)
		}
		out.ModelKey = key
		modelKey = &key
	}
	drill, after, limit := drillFingerprint(filter, modelKey), 0, 200
	if filter.Before != nil {
		position, err := s.locate(*filter.Before, drill)
		if err != nil {
			return EventList{}, err
		}
		after = position + 1
	}
	if filter.Limit != nil {
		if *filter.Limit < 0 {
			return out, errors.New("明细条数上限不能为负")
		}
		limit = min(1000, *filter.Limit)
	}
	out.Rows = make([]EventRow, 0, min(limit, len(s.rows)+len(s.drill)))
	matchingPart := func(e model.UsageEvent) *model.ModelUsage {
		if modelKey != nil && e.SessionUsage != nil && len(e.SessionUsage.Models) > 1 {
			for i, part := range e.SessionUsage.Models {
				if s.Pricing().UsageModelKey(e.Agent, part.Model, true) == *modelKey {
					return &e.SessionUsage.Models[i]
				}
			}
		}
		return nil
	}
	addEvent := func(i int, item history.QueryEvent) error {
		row, err := s.eventRow(&s.rows[i], item.Event, drill)
		if err != nil {
			return err
		}
		if part := matchingPart(item.Event); part != nil {
			total := item.Event.TokenCounts()
			row.SessionTotal = &total
			row.Model, row.ObservedRequests, row.PartialUsage = part.Model, part.Requests, part.Partial
			row.setTokens(part.Tokens.ToBig())
			row.RequestUsage = make([]model.SessionRequest, 0, part.Requests)
			for _, detail := range item.Event.SessionUsage.Rows {
				if detail.Model == part.Model {
					row.RequestUsage = append(row.RequestUsage, detail)
				}
			}
		}
		out.Rows = append(out.Rows, row)
		return nil
	}
	addRollup := func(i int) error {
		row, err := s.rollupRow(i, drill)
		if err != nil {
			return err
		}
		out.Rows = append(out.Rows, row)
		return nil
	}
	if modelKey == nil && filter.Project == nil && filter.Day == nil {
		out.Total = uint64(len(s.rows)) + uint64(len(s.drill))
		if after < len(s.rows) && limit > 0 {
			if err := s.forEachEvent(ctx, after, after+min(limit, len(s.rows)-after), addEvent); err != nil {
				return EventList{}, err
			}
		}
		for i := max(0, after-len(s.rows)); i < len(s.drill) && len(out.Rows) < limit; i++ {
			if err := addRollup(i); err != nil {
				return EventList{}, err
			}
		}
		return out, ctx.Err()
	}
	var err error
	if positions, ok := s.detailPositions(modelKey, filter.Project, filter.Day); ok {
		out.Total = uint64(len(positions))
		err = s.indexedEvents(ctx, positions, after, limit, addEvent)
	} else {
		err = s.forEachEvent(ctx, 0, len(s.rows), func(i int, item history.QueryEvent) error {
			e := item.Event
			if filter.Day != nil && civilDate(e.TS.In(s.Timezone())) != *filter.Day ||
				modelKey != nil && matchingPart(e) == nil && s.Pricing().UsageModelKey(e.Agent, e.Model, e.ModelMissing) != *modelKey ||
				filter.Project != nil && e.Project != *filter.Project {
				return nil
			}
			out.Total++
			if i >= after && len(out.Rows) < limit {
				return addEvent(i, item)
			}
			return nil
		})
	}
	if err != nil {
		return EventList{}, err
	}
	for i := range s.drill {
		r := &s.drill[i]
		if modelKey != nil && r.key.model != *modelKey || filter.Day != nil && r.key.day != *filter.Day ||
			filter.Project != nil && *filter.Project != model.UnknownProject {
			continue
		}
		out.Total++
		if len(s.rows)+i >= after && len(out.Rows) < limit {
			if err = addRollup(i); err != nil {
				return EventList{}, err
			}
		}
	}
	return out, ctx.Err()
}

func (s *Snapshot) forEachEvent(ctx context.Context, from, to int, visit func(int, history.QueryEvent) error) error {
	for start := from; start < to; start += pageBatch {
		rows, err := s.prepared.Read.FetchQueryEvents(ctx, s.eventIDs(start, min(start+pageBatch, to)))
		if err != nil {
			return err
		}
		for i, row := range rows {
			if err = visit(start+i, row); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (s *Snapshot) eventRow(idx *rowIndex, e model.UsageEvent, drill string) (EventRow, error) {
	cursor, err := s.cursor(drill, timeutil.FormatTimestampUTC(idx.TS), idx.RecordID, idx.sequence, nil)
	if err != nil {
		return EventRow{}, err
	}
	local := e.TS.In(s.Timezone())
	r := EventRow{TS: civilDate(local) + local.Format(" 15:04:05"), RecordID: e.RecordID,
		Cursor: cursor, RowID: "event:" + strconv.FormatInt(idx.ID, 10),
		Agent: e.Agent, Model: e.Model, SessionID: e.SessionID, Project: e.Project,
		SessionInitialCWD: e.SessionInitialCWD, EventCWD: e.EventCWD, ModelMissing: e.ModelMissing, ObservedRequests: e.ObservedRequests, CWDEvidence: e.CWDEvidence}
	if e.SessionUsage != nil {
		r.RequestUsage = e.SessionUsage.Rows
	}
	r.setTokens(e.TokenCounts().ToBig())
	if e.ModelMissing {
		return r, nil
	}
	if estimate := s.Pricing().EstimateForAgent(e.Agent, e.Model, e.TokenCounts(), e.TS); estimate != nil {
		if estimate.CoversUsedTokens(e.TokenCounts()) {
			r.CostUSD = &estimate.Cost
		}
		lines := make([]EventCostLine, 0, len(estimate.Lines))
		for _, line := range estimate.Lines {
			lines = append(lines, EventCostLine{
				Kind: line.Kind, Tokens: bigint.FromUint64(line.Tokens), UnitPrice: line.UnitPrice, Subtotal: line.Subtotal,
				Priced: line.Priced, RateKind: line.RateKind, Overflow: line.Overflow,
			})
		}
		r.CostBreakdown = &EventCostBreakdown{
			Matched: estimate.Matched, Basis: estimate.Basis, BasisValue: bigint.FromUint64(estimate.BasisValue),
			SegmentLabel: estimate.SegmentLabel, Lines: lines, CostUSD: estimate.Cost,
			Unknown: estimate.Unknown, Complete: estimate.Complete, ExcludedCandidateWarning: estimate.ExcludedCandidateWarning,
			CacheWriteSplitEstimated: estimate.CacheWriteSplitEstimated, CachePriceZeroEstimated: estimate.CachePriceZeroEstimated,
		}
	}
	var identity *string
	for _, b := range s.prepared.RollupSelection.CoveredDetail {
		if b.App != e.Agent {
			continue
		}
		if identity == nil {
			key := s.Pricing().CanonicalModelIdentity(e.Model)
			identity = &key
		}
		if b.ModelIdentity != *identity || b.Since != nil && e.TS.After(*b.Since) {
			continue
		}
		if b.SourceTZ == "local" {
			continue // a daily source must carry its own named zone
		}
		loc, _, err := timeutil.ResolveTZ(&b.SourceTZ)
		if err == nil && civilDate(e.TS.In(loc)) == b.Day {
			r.CoveredByRollup = &b.Day
			break
		}
	}
	return r, nil
}

func (e *EventRow) setTokens(t model.BigTokenCounts) {
	e.Input, e.Output, e.CacheWrite, e.CacheRead = t.Input, t.Output, t.CacheWrite, t.CacheRead
	if t.CacheWriteSplitKnown {
		e.CacheWrite5m, e.CacheWrite1h = &t.CacheWrite5m, &t.CacheWrite1h
	}
}

func civilDate(t time.Time) string {
	y := t.Year()
	if y < 0 {
		return fmt.Sprintf("-%06d%s", -y, t.Format("-01-02"))
	}
	return t.Format(time.DateOnly)
}
