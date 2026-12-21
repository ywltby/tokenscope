package report

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type rollupDetailKey struct {
	day, identity string
	app           model.AgentKind
}

type rollupBucketKey struct {
	rollupDetailKey
	sourceTZ string
}

type rollupBucket struct {
	rows                 []int
	requests             uint64
	tokens               model.BigTokenCounts
	first, latest        *time.Time
	boundaryUnknown      bool
	hasDetail            bool
	detailSnapshotCount  uint64
	detailSnapshotTokens model.BigTokenCounts
}

type rollupZone struct {
	loc     *time.Location
	buckets map[rollupDetailKey]*rollupBucket
	apps    map[model.AgentKind]struct{}
	days    map[string][]int64
}

// selectRollups freezes day-level source choices independently of the summary,
// drill, or event filters that will later use them.
func selectRollups(ctx context.Context, read *history.ReadSnapshot, rows []history.StoredRollup, by aggregate.GroupBy,
	rng timeutil.QueryRange, tzLabel string, agent *model.AgentKind, mode RollupsMode, prices *pricing.Pricing) (aggregate.RollupSelection, error) {
	var out aggregate.RollupSelection
	if len(rows) == 0 || mode == DetailOnly {
		return out, nil
	}
	inAgent := func(r history.StoredRollup) bool { return agent == nil || r.App == *agent }
	from, to := rollupRangeDates(rng)
	inDays := func(r history.StoredRollup) bool {
		day, err := timeutil.ParseCivilDate(r.Day)
		return err == nil && (from == nil || !day.Before(*from)) && (to == nil || !day.After(*to))
	}
	if rng.Kind() == timeutil.RangeInstant {
		// The civil span is in the display zone, even for rows whose source
		// zones differ. Day totals themselves never enter instant queries.
		out.Coverage.RollupsExcludedForInstantRange = slices.ContainsFunc(rows, func(r history.StoredRollup) bool {
			return inAgent(r) && inDays(r)
		})
		return out, nil
	}

	daySensitive := by == aggregate.ByDay || rng.Kind() == timeutil.RangeDay
	zones := make(map[string]*rollupZone)
	buckets := make(map[rollupBucketKey]*rollupBucket)
	mismatches := make([]string, 0)
	invalid := make(map[string]bool)
	for i, r := range rows {
		if !inAgent(r) || (rng.Kind() == timeutil.RangeDay && !inDays(r)) {
			continue
		}
		if invalid[r.SourceTZ] || strings.EqualFold(r.SourceTZ, "local") || (daySensitive && r.SourceTZ != tzLabel) {
			if !slices.Contains(mismatches, r.SourceTZ) {
				mismatches = append(mismatches, r.SourceTZ)
			}
			continue
		}
		zone := zones[r.SourceTZ]
		if zone == nil {
			loc, _, err := timeutil.ResolveTZ(&r.SourceTZ)
			if err != nil {
				// Source labels must name a zone, not request resolution of
				// the current host timezone.
				invalid[r.SourceTZ] = true
				mismatches = append(mismatches, r.SourceTZ)
				continue
			}
			zone = &rollupZone{loc: loc, buckets: make(map[rollupDetailKey]*rollupBucket),
				apps: make(map[model.AgentKind]struct{}), days: make(map[string][]int64)}
			zones[r.SourceTZ] = zone
		}
		identity := prices.CanonicalModelIdentity(r.Model)
		detailKey := rollupDetailKey{day: r.Day, identity: identity, app: r.App}
		key := rollupBucketKey{rollupDetailKey: detailKey, sourceTZ: r.SourceTZ}
		bucket := buckets[key]
		if bucket == nil {
			bucket = &rollupBucket{}
			buckets[key], zone.buckets[detailKey] = bucket, bucket
			if date, err := timeutil.ParseCivilDate(r.Day); err == nil {
				zone.days[identity] = append(zone.days[identity], date.Unix())
			}
		}
		zone.apps[r.App] = struct{}{}
		if err := bucket.addRow(i, r); err != nil {
			return aggregate.RollupSelection{}, err
		}
	}
	for _, label := range slices.Sorted(maps.Keys(zones)) {
		if err := zones[label].collectDetail(ctx, read, agent, prices); err != nil {
			return aggregate.RollupSelection{}, err
		}
	}

	keys := slices.SortedFunc(maps.Keys(buckets), func(a, b rollupBucketKey) int {
		return cmp.Or(cmp.Compare(a.day, b.day), cmp.Compare(a.app.String(), b.app.String()),
			cmp.Compare(a.identity, b.identity), cmp.Compare(a.sourceTZ, b.sourceTZ))
	})
	var legacy, multi uint64
	conflicts := make(map[string]struct{})
	for _, key := range keys {
		b := buckets[key]
		if !b.hasDetail {
			out.Coverage.RollupBuckets++
			appendRollupRows(&out, rows, b.rows)
			continue
		}
		class, conflict := ccsimport.ClassifyCoverage(b.detailSnapshotCount, b.detailSnapshotTokens, b.requests, b.tokens)
		switch class {
		case ccsimport.CoverageDetailCovers:
			out.Coverage.DetailBuckets++
			out.Coverage.DetailSelectedBuckets++
		case ccsimport.CoverageRollupSupplements:
			out.Coverage.CoveredBuckets++
			out.Coverage.CoveredDetailTokens = out.Coverage.CoveredDetailTokens.Add(b.detailSnapshotTokens)
			var since *time.Time
			if b.boundaryUnknown {
				legacy++
			} else if b.first != nil {
				cut := *b.first
				since = &cut
				if b.latest.After(cut) {
					multi++
				}
			}
			appendRollupRows(&out, rows, b.rows)
			out.CoveredDetail = append(out.CoveredDetail, aggregate.CoveredBucket{
				Day: key.day, App: key.app, ModelIdentity: key.identity, SourceTZ: key.sourceTZ, Since: since,
			})
		case ccsimport.CoverageUnresolved:
			out.Coverage.DetailBuckets++
			out.Coverage.UnresolvedBuckets++
			out.Coverage.UnresolvedCoveredTokens = out.Coverage.UnresolvedCoveredTokens.Add(b.tokens)
			conflicts[string(conflict)] = struct{}{}
		}
	}
	out.Coverage.ConflictKinds = slices.Sorted(maps.Keys(conflicts))
	out.Coverage.TimezoneMismatch = rollupMismatchNotice(mismatches, tzLabel)
	if legacy > 0 {
		msg := fmt.Sprintf("有 %d 个日期/模型桶的日汇总没有可核对的来源快照时刻"+
			"（旧版导入的批次时间在读取结束后才生成，或该行没有导入批次关联）：这些桶按"+
			"整桶信任口径统计，快照之后到达的请求可能被少算。来源汇总内容更新后重新导入"+
			"会写入可核对的快照时刻；也可以对照请求明细核对这段区间。", legacy)
		out.Coverage.LegacyBoundary = &msg
	}
	if multi > 0 {
		msg := fmt.Sprintf("有 %d 个日期/模型桶的日汇总来自不同时刻导入的批次："+
			"覆盖边界只能取最早的来源快照时刻，落在批次之间的明细已按明细计入，"+
			"可能与较晚批次的汇总重复；这些桶请对照请求明细核对。", multi)
		out.Coverage.MultiBatchBoundary = &msg
	}
	return out, nil
}

func rollupRangeDates(rng timeutil.QueryRange) (from, to *time.Time) {
	first, last := rng.DateBounds()
	date := func(s string) *time.Time {
		if s == "" {
			return nil
		}
		t, err := timeutil.ParseCivilDate(s)
		if err != nil {
			return nil // DateBounds emits only canonical dates.
		}
		return &t
	}
	return date(first), date(last)
}

func (b *rollupBucket) addRow(index int, row history.StoredRollup) error {
	b.rows = append(b.rows, index)
	var err error
	b.requests, err = model.CheckedAddU64(b.requests, row.RequestCount)
	if err != nil {
		return fmt.Errorf("日汇总请求数累计超出可表示范围: %w", err)
	}
	b.tokens = b.tokens.AddCounts(row.Tokens)
	if !row.BoundaryKnown || row.ImportAt == nil {
		b.boundaryUnknown = true
		return nil
	}
	if b.first == nil || row.ImportAt.Before(*b.first) {
		b.first = row.ImportAt
	}
	if b.latest == nil || row.ImportAt.After(*b.latest) {
		b.latest = row.ImportAt
	}
	return nil
}

func (z *rollupZone) collectDetail(ctx context.Context, read *history.ReadSnapshot, app *model.AgentKind, prices *pricing.Pricing) error {
	scanApp := app
	if len(z.apps) == 1 {
		for a := range z.apps {
			scanApp = &a
		}
	}
	visit := func(e model.UsageEvent) error {
		if _, ok := z.apps[e.Agent]; !ok {
			return nil
		}
		day := timeutil.FormatCivilDate(e.TS.In(z.loc))
		identity := prices.CanonicalModelIdentity(e.Model)
		b := z.buckets[rollupDetailKey{day: day, identity: identity, app: e.Agent}]
		if b == nil {
			return nil
		}
		b.hasDetail = true
		if !b.boundaryUnknown && b.first != nil && e.TS.After(*b.first) {
			return nil
		}
		n, err := model.CheckedAddU64(b.detailSnapshotCount, 1)
		if err != nil {
			return fmt.Errorf("明细桶快照内请求数累计超出可表示范围: %w", err)
		}
		b.detailSnapshotCount = n
		b.detailSnapshotTokens = b.detailSnapshotTokens.AddCounts(e.TokenCounts())
		return nil
	}
	// Bound the scan by each model's civil days. Padding covers UTC offsets
	// and midnight transitions. The exact source day is still checked above.
	const day = 86400
	for _, days := range z.days {
		slices.Sort(days)
	}
	return read.CoverageIdentities(ctx, func(id string) error {
		identity := prices.CanonicalModelIdentity(id)
		days := z.days[identity]
		// Keep direct matches as well as aliases, including identities
		// persisted under a previous naming rule.
		if direct := z.days[id]; identity != id && len(direct) != 0 {
			days = slices.Concat(days, direct)
			slices.Sort(days)
		}
		for len(days) > 0 {
			first, end := days[0]-day, days[0]+2*day
			days = days[1:]
			for len(days) > 0 && days[0]-day <= end {
				end = days[0] + 2*day
				days = days[1:]
			}
			if err := read.ScanCoverageEvents(ctx, scanApp, id, first, end, visit); err != nil {
				return err
			}
		}
		return nil
	})
}

func appendRollupRows(out *aggregate.RollupSelection, rows []history.StoredRollup, indices []int) {
	for _, i := range indices {
		r := rows[i]
		out.Contributions = append(out.Contributions, aggregate.RollupContribution{
			Day: r.Day, SourceTZ: r.SourceTZ, App: r.App, Model: r.Model,
			Tokens: r.Tokens, Requests: r.RequestCount, SourceCostUSD: r.SourceCostUSD, Source: r.LogicalSource,
		})
	}
}

func rollupMismatchNotice(mismatches []string, label string) *string {
	if len(mismatches) == 0 {
		return nil
	}
	msg := fmt.Sprintf("日汇总按来源统计时区（%s）生成，与当前展示时区（%s）不同；"+
		"按日筛选或分组时不重切日期，这部分历史只在「不限日期」的总量视图计入。"+
		"可切换展示时区到来源时区，或只看请求明细。", strings.Join(mismatches, "、"), label)
	return &msg
}
