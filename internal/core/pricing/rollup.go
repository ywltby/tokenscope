package pricing

import (
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	maxRollupFallbackScenarios = 64
	maxRollupLPRivals          = 8
	maxRollupLPDecimalSpan     = 256
)

// rollupScenarioCount enforces a single budget before any multiplication.
// Overflow cannot turn an inadmissibly large Cartesian product into zero.
func rollupScenarioCount(dimensions []int) (int, bool) {
	n := 1
	for _, d := range dimensions {
		if d <= 0 || d > maxRollupFallbackScenarios/n {
			return 0, false
		}
		n *= d
	}
	return n, true
}

// rollupLPMax maximizes the objective over a bounded polyhedron A x <= b.
// A constraint row contains its right hand side as its final member. Each
// candidate intersection is solved and checked with exact math/big rationals
// through decimal.BigRat, not by converting vertices back to decimals.
func rollupLPMax(constraints [][]decimal.BigRat, objective []decimal.BigRat) (best decimal.BigRat, found bool) {
	n, m := len(objective), len(constraints)
	if n == 0 || m < n {
		return best, false
	}
	choice := make([]int, n)
	var visit func(depth, first int)
	visit = func(depth, first int) {
		if depth != n {
			for i := first; i <= m-(n-depth); i++ {
				choice[depth] = i
				visit(depth+1, i+1)
			}
			return
		}
		x, ok := rollupLPIntersection(constraints, choice)
		if !ok {
			return
		}
		for _, row := range constraints {
			if rollupDot(row[:n], x).Cmp(row[n]) > 0 {
				return
			}
		}
		value := rollupDot(objective, x)
		if !found || best.Cmp(value) < 0 {
			best, found = value, true
		}
	}
	visit(0, 0)
	return best, found
}

func rollupLPIntersection(constraints [][]decimal.BigRat, choice []int) ([]decimal.BigRat, bool) {
	n := len(choice)
	cells := make([]decimal.BigRat, n*(n+1))
	matrix := make([][]decimal.BigRat, n)
	for i, row := range choice {
		matrix[i] = cells[i*(n+1) : (i+1)*(n+1)]
		copy(matrix[i], constraints[row])
	}
	for col := range n {
		pivot := col
		for pivot < n && matrix[pivot][col].IsZero() {
			pivot++
		}
		if pivot == n {
			return nil, false
		}
		matrix[pivot], matrix[col] = matrix[col], matrix[pivot]
		row := matrix[col]
		divisor := row[col]
		for j := col; j <= n; j++ {
			var err error
			row[j], err = row[j].Div(divisor)
			if err != nil {
				return nil, false
			}
		}
		for i, other := range matrix {
			if i == col {
				continue
			}
			factor := other[col]
			if factor.IsZero() {
				continue
			}
			for j := col; j <= n; j++ {
				if !row[j].IsZero() {
					other[j] = other[j].Sub(factor.Mul(row[j]))
				}
			}
		}
	}
	answer := make([]decimal.BigRat, n)
	for i, row := range matrix {
		answer[i] = row[n]
	}
	return answer, true
}

func rollupDot(left, right []decimal.BigRat) (total decimal.BigRat) {
	for k, x := range left {
		y := right[k]
		if !x.IsZero() && !y.IsZero() {
			total = total.Add(x.Mul(y))
		}
	}
	return total
}

// rollupCouldWin tests whether an entry might maximize the cost over an
// arbitrary strictly positive token ratio on the current support. A convex
// combination of rivals which weakly dominates it in every component and
// strictly dominates it somewhere is an exact witness that it cannot win.
func rollupCouldWin(own []decimal.Decimal, rivals [][]decimal.Decimal) bool {
	distinct := make([][]decimal.Decimal, 0, len(rivals))
	for _, rival := range rivals {
		if len(rival) != len(own) || rollupEqualPrices(own, rival) {
			continue
		}
		duplicated := false
		for _, other := range distinct {
			if rollupEqualPrices(rival, other) {
				duplicated = true
				break
			}
		}
		if !duplicated {
			distinct = append(distinct, rival)
		}
	}
	for _, rival := range distinct {
		dominates := true
		for k, price := range rival {
			if price.Cmp(own[k]) < 0 {
				dominates = false
				break
			}
		}
		if dominates {
			// Equal vectors were removed above.
			return false
		}
	}
	n := len(distinct)
	if n <= 1 || len(own) == 1 || n > maxRollupLPRivals {
		return true
	}
	minLSB, maxMSB := int32(0), int32(0)
	seen := false
	deltas := make([][]decimal.Decimal, n)
	for i, rival := range distinct {
		deltas[i] = make([]decimal.Decimal, len(own))
		for k, price := range rival {
			delta, err := price.CheckedSub(own[k])
			if err != nil {
				return true
			}
			deltas[i][k] = delta
			if !delta.IsZero() {
				lsb, msb := delta.LSBExp10(), delta.MSBExp10()
				if seen {
					minLSB, maxMSB = min(minLSB, lsb), max(maxMSB, msb)
				} else {
					minLSB, maxMSB, seen = lsb, msb, true
				}
			}
		}
	}
	if maxMSB-minLSB > maxRollupLPDecimalSpan {
		return true
	}
	one := decimal.RatFromDecimal(decimal.FromInt64(1))
	minusOne := decimal.RatFromDecimal(decimal.FromInt64(-1))
	var zero decimal.BigRat
	constraints := make([][]decimal.BigRat, n+2+len(own))
	for i := range constraints {
		constraints[i] = make([]decimal.BigRat, n+1)
	}
	for i := range n {
		constraints[i][i] = minusOne // each rival weight >= 0
	}
	for i := range n + 1 {
		constraints[n][i] = one        // weights sum <= 1
		constraints[n+1][i] = minusOne // weights sum >= 1
	}
	objective := make([]decimal.BigRat, n)
	for i, row := range deltas {
		for k, d := range row {
			value, err := decimal.RatFromScaledInteger(d, minLSB)
			if err != nil {
				return true
			}
			constraints[n+2+k][i] = zero.Sub(value)
			objective[i] = objective[i].Add(value)
		}
	}
	best, feasible := rollupLPMax(constraints, objective)
	return !feasible || best.IsZero() || best.IsNegative()
}

func rollupEqualPrices(a, b []decimal.Decimal) bool {
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if v.Cmp(b[i]) != 0 {
			return false
		}
	}
	return true
}

type rollupItem uint8

const (
	rollupInput rollupItem = iota
	rollupOutput
	rollupCacheWrite
	rollupCacheRead
	rollupItemCount
)

func (item rollupItem) tokenSlot(t *model.TokenCounts) *uint64 {
	switch item {
	case rollupInput:
		return &t.Input
	case rollupOutput:
		return &t.Output
	case rollupCacheWrite:
		return &t.CacheWrite
	default:
		return &t.CacheRead
	}
}

func (item rollupItem) setPrice(r *PriceRates, v decimal.Decimal) {
	spec := FixedRate(v)
	switch item {
	case rollupInput:
		r.Input = spec
	case rollupOutput:
		r.Output = spec
	case rollupCacheWrite:
		r.CacheWrite = spec
	case rollupCacheRead:
		r.CacheRead = spec
	}
}

func (item rollupItem) matches(kind CostLineKind) bool {
	switch item {
	case rollupInput:
		return kind == CostInput
	case rollupOutput:
		return kind == CostOutput
	case rollupCacheWrite:
		return kind == CostCacheWrite || kind == CostCacheWrite5m || kind == CostCacheWrite1h
	default:
		return kind == CostCacheRead
	}
}

func (item rollupItem) linePrice(est *CostEstimate) *decimal.Decimal {
	for _, line := range est.Lines {
		if item.matches(line.Kind) {
			if line.Priced {
				return line.UnitPrice
			}
			break
		}
	}
	return nil
}

// EstimateRollup prices only the buckets whose rates can be proved across
// possible requests contributing to a source day. Day's civil date fields
// are interpreted in sourceTZ. Nil day or zone uses conservative worlds.
func (p *Pricing) EstimateRollup(raw string, tokens model.TokenCounts, day *time.Time, sourceTZ *time.Location) *CostEstimate {
	cands := p.collectCandidates(raw)
	if len(cands) == 0 {
		return nil
	}
	used := make([]rollupItem, 0, rollupItemCount)
	for item := range rollupItemCount {
		if *item.tokenSlot(&tokens) != 0 {
			used = append(used, item)
		}
	}
	var ledger [rollupItemCount]rollupProof
	completeEntries := make([]bool, len(cands))
	if len(used) != 0 {
		bases := rollupBasisReps(cands, tokens.PromptTokens())
		if instants, ok := rollupDayInstants(cands, day, sourceTZ); ok {
			for _, at := range instants {
				for _, basis := range bases {
					var units []rollupUnit
					for i, c := range cands {
						rules := matchingTimeRules(&c.entry.Plan, at, basis)
						units = rollupPushUnits(units, i, c.entry, rules, basis)
					}
					rollupJudgeScenario(units, basis, tokens, used, &ledger, completeEntries)
				}
			}
		} else if layouts, dims, count, ok := rollupFallbackLayouts(cands); ok {
			// The product has already been checked against one global cap
			// across all enabled schedules of all candidates, not per entry.
			offsets := make([]int, len(dims))
			for range count {
				for _, basis := range bases {
					var units []rollupUnit
					for i, c := range cands {
						rules := make([]timeRule, 0, len(layouts[i]))
						for _, choice := range layouts[i] {
							var period *SchedulePeriod
							if choice.choice >= 0 {
								if k := offsets[choice.choice]; k != 0 {
									period = &choice.schedule.Periods[k-1]
								}
							}
							rules = append(rules, timeRule{schedule: choice.schedule, period: period})
						}
						units = rollupPushUnits(units, i, c.entry, rules, basis)
					}
					rollupJudgeScenario(units, basis, tokens, used, &ledger, completeEntries)
				}
				for i := len(offsets) - 1; i >= 0; i-- {
					offsets[i]++
					if offsets[i] < dims[i] {
						break
					}
					offsets[i] = 0
				}
			}
		}
	}

	// Use the last base template tied for most matching provable rates,
	// consistent with the baseline's max_by_key.
	baseIndex, best := 0, -1
	for i, c := range cands {
		est := estimateEntry(c.entry, 0, tokens, nil)
		matches := 0
		for _, item := range used {
			proof := ledger[item]
			if line := item.linePrice(&est); proof.state == rollupAgreed && line != nil && line.Cmp(proof.rate) == 0 {
				matches++
			}
		}
		if matches >= best {
			baseIndex, best = i, matches
		}
	}
	base := cands[baseIndex]
	var rates PriceRates
	for _, item := range used {
		proof := ledger[item]
		if proof.state == rollupAgreed && proof.anyExplicit {
			item.setPrice(&rates, proof.rate)
		}
	}
	flat := *base.entry
	flat.Plan = PricePlan{Basis: base.entry.Plan.Basis, Application: base.entry.Plan.Application, Base: rates}
	est := estimateEntry(&flat, 0, tokens, nil)
	for _, item := range used {
		if ledger[item].state != rollupAgreed {
			rollupForceUnpriced(&est, &tokens, item)
		}
	}
	if proof := ledger[rollupCacheWrite]; proof.state == rollupAgreed && proof.splitEstimated {
		est.CacheWriteSplitEstimated = true
	}
	for _, item := range used {
		proof := ledger[item]
		if proof.state != rollupAgreed || !proof.assumedZeroUsed {
			continue
		}
		for _, line := range est.Lines {
			if item.matches(line.Kind) && line.Priced {
				est.CachePriceZeroEstimated = true
				break
			}
		}
	}
	est.Complete = est.Unknown.Total().IsZero() && !est.CachePriceZeroEstimated && !est.CacheWriteSplitEstimated
	completeCount := 0
	for _, complete := range completeEntries {
		if complete {
			completeCount++
		}
	}
	reason := "highest_partial_cost"
	if completeCount != 0 {
		reason = "highest_complete_cost"
	}
	var channel *string
	if prefix, _, ok := strings.Cut(base.entry.Display, "/"); ok {
		channel = &prefix
	}
	est.Matched = &MatchedCandidate{
		RawKey: base.entry.Display, Channel: channel, Source: tierName(base.entry.Tier),
		Official:   officialCandidate(base.entry),
		MatchedKey: base.entry.Prefix, MatchMode: base.mode, CandidateCount: len(cands), Reason: reason,
		CompleteCandidateCount: completeCount, IncompleteCandidateCount: len(cands) - completeCount,
	}
	est.ExcludedIncompleteSchedules = 0
	est.ExcludedCandidateWarning = nil
	return &est
}

type rollupChoice struct {
	schedule *PriceSchedule
	choice   int // -1 for an always-present schedule-level fallback
}

// For each schedule independently use {None} union periods. Holding every
// other schedule at its default would miss simultaneous period matches.
func rollupFallbackLayouts(cands []candidate) (layouts [][]rollupChoice, dims []int, count int, ok bool) {
	layouts = make([][]rollupChoice, len(cands))
	count = 1
	for i, cand := range cands {
		for j := range cand.entry.Plan.Schedules {
			sched := &cand.entry.Plan.Schedules[j]
			if _, err := scheduleLocation(sched); err != nil {
				continue
			}
			choice := rollupChoice{schedule: sched, choice: -1}
			if len(sched.Periods) != 0 {
				// len(periods)+1 would itself overflow for an invalid
				// near-max dimension. Compare against the cap first.
				if len(sched.Periods) >= maxRollupFallbackScenarios {
					return nil, nil, 0, false
				}
				choice.choice = len(dims)
				dims = append(dims, len(sched.Periods)+1)
				count, ok = rollupScenarioCount(dims)
				if !ok {
					return nil, nil, 0, false
				}
			}
			layouts[i] = append(layouts[i], choice)
		}
	}
	return layouts, dims, count, true
}

func rollupBasisReps(cands []candidate, limit uint64) []uint64 {
	bases := []uint64{0}
	add := func(segments []PriceSegment) {
		for _, seg := range segments {
			if seg.MinTokens <= limit {
				bases = append(bases, seg.MinTokens)
			}
			if seg.MaxTokens != nil && *seg.MaxTokens <= limit {
				bases = append(bases, *seg.MaxTokens)
			}
		}
	}
	for _, c := range cands {
		add(c.entry.Plan.Segments)
		for _, schedule := range c.entry.Plan.Schedules {
			add(schedule.Segments)
		}
	}
	slices.Sort(bases)
	return slices.Compact(bases)
}

type rollupUnit struct {
	entry     *Entry
	rule      *timeRule
	candidate int
}

func rollupPushUnits(out []rollupUnit, candidate int, entry *Entry, rules []timeRule, basis uint64) []rollupUnit {
	before := len(out)
	for i := range rules {
		r := &rules[i]
		if r.period == nil && !ratesDeclared(&r.schedule.Prices) {
			segment := selectSegmentIn(r.schedule.Segments, basis)
			if segment == nil || !ratesDeclared(&segment.Prices) {
				continue
			}
		}
		out = append(out, rollupUnit{entry: entry, rule: r, candidate: candidate})
	}
	if len(out) == before {
		out = append(out, rollupUnit{entry: entry, candidate: candidate})
	}
	return out
}

type rollupUnitProbe struct {
	rate        [rollupItemCount]*decimal.Decimal
	assumedZero [rollupItemCount]bool
	split       bool
}

func rollupProbe(u rollupUnit, basis uint64, tokens model.TokenCounts, used []rollupItem) rollupUnitProbe {
	est := estimateEntry(u.entry, basis, tokens, u.rule)
	p := rollupUnitProbe{split: est.CacheWriteSplitEstimated}
	for _, item := range used {
		allPriced := true
		for _, line := range est.Lines {
			if !item.matches(line.Kind) {
				continue
			}
			allPriced = allPriced && line.Priced
			if line.Priced && p.rate[item] == nil {
				p.rate[item] = line.UnitPrice
			}
			p.assumedZero[item] = p.assumedZero[item] || line.RateKind == RateAssumedZero
		}
		if !allPriced {
			p.rate[item] = nil
		}
	}
	return p
}

func (p *rollupUnitProbe) completeFor(support []rollupItem) bool {
	for _, item := range support {
		if p.rate[item] == nil || p.assumedZero[item] || (item == rollupCacheWrite && p.split) {
			return false
		}
	}
	return true
}

type rollupAgreement uint8

const (
	rollupNotSeen rollupAgreement = iota
	rollupAgreed
	rollupAmbiguous
)

type rollupProof struct {
	state           rollupAgreement
	rate            decimal.Decimal
	anyExplicit     bool
	assumedZeroUsed bool
	splitEstimated  bool
}

func (p *rollupProof) record(rate *decimal.Decimal, assumed, split bool) {
	switch {
	case rate == nil:
		p.state = rollupAmbiguous
		return
	case p.state == rollupNotSeen:
		p.state, p.rate = rollupAgreed, *rate
	case p.state == rollupAgreed && p.rate.Cmp(*rate) != 0:
		p.state = rollupAmbiguous
	}
	p.anyExplicit = p.anyExplicit || !assumed
	p.assumedZeroUsed = p.assumedZeroUsed || assumed
	p.splitEstimated = p.splitEstimated || split
}

func rollupJudgeScenario(units []rollupUnit, basis uint64, tokens model.TokenCounts, used []rollupItem, ledger *[rollupItemCount]rollupProof, complete []bool) {
	probes := make([]rollupUnitProbe, len(units))
	for i, unit := range units {
		probes[i] = rollupProbe(unit, basis, tokens, used)
	}
	pool := make([]int, 0, len(units))
	support := make([]rollupItem, 0, len(used))
	full := 1<<len(used) - 1
	for bits := 1; bits <= full; bits++ {
		support = support[:0]
		for k, item := range used {
			if bits&(1<<k) != 0 {
				support = append(support, item)
			}
		}
		pool = pool[:0]
		for i := range probes {
			if probes[i].completeFor(support) {
				pool = append(pool, i)
			}
		}
		if len(pool) != 0 {
			if bits == full {
				for _, i := range pool {
					complete[units[i].candidate] = true
				}
			}
		} else {
			// No semantically complete unit on this support: compare
			// known subtotals, but a winning missing rate remains unknown.
			for i := range probes {
				pool = append(pool, i)
			}
		}
		prices := make([][]decimal.Decimal, len(pool))
		for k, selected := range pool {
			prices[k] = make([]decimal.Decimal, len(support))
			for j, item := range support {
				if spec := probes[selected].rate[item]; spec != nil {
					prices[k][j] = *spec
				}
			}
		}
		rivals := make([][]decimal.Decimal, 0, len(pool))
		for k, selected := range pool {
			rivals = append(rivals[:0], prices[:k]...)
			rivals = append(rivals, prices[k+1:]...)
			if rollupCouldWin(prices[k], rivals) {
				probe := &probes[selected]
				for _, item := range support {
					ledger[item].record(probe.rate[item], probe.assumedZero[item], item == rollupCacheWrite && probe.split)
				}
			}
		}
	}
}

func rollupForceUnpriced(est *CostEstimate, tokens *model.TokenCounts, item rollupItem) {
	for i := range est.Lines {
		line := &est.Lines[i]
		if item.matches(line.Kind) {
			// These are non-negative subtotals already included in Cost.
			// Removing one cannot cross the arithmetic range.
			var err error
			est.Cost, err = est.Cost.CheckedSub(line.Subtotal)
			if err != nil {
				panic("removing an accounted rollup subtotal crossed the decimal arithmetic boundary")
			}
			line.Subtotal = decimal.Decimal{}
			line.Priced = false
			line.UnitPrice = nil
			line.RateKind = RateUnknown
			line.Overflow = false
		}
	}
	if unknown := item.tokenSlot(&est.Unknown); *unknown < *item.tokenSlot(tokens) {
		*unknown = *item.tokenSlot(tokens)
	}
	if item == rollupCacheWrite {
		est.CacheWriteSplitEstimated = false
	}
	est.CachePriceZeroEstimated = false
	for _, line := range est.Lines {
		if line.RateKind == RateAssumedZero {
			est.CachePriceZeroEstimated = true
			break
		}
	}
	est.Complete = false
}

var (
	rollupEarliest = time.Date(-9999, 1, 1, 0, 0, 0, 0, time.UTC).Add(25*time.Hour + 59*time.Minute + 59*time.Second)
	rollupLatest   = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC).Add(-25*time.Hour - 59*time.Minute - 59*time.Second)
)

func rollupCivilDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func rollupInstantFits(t time.Time) bool {
	return !t.Before(rollupEarliest) && !t.After(rollupLatest)
}

// rollupDayInstants partitions the absolute source day before the request
// matcher is called. Each represented time has its real simultaneous rules,
// including cross-zone weekdays, gaps, and both occurrences of a fold.
func rollupDayInstants(cands []candidate, day *time.Time, sourceTZ *time.Location) ([]time.Time, bool) {
	if day == nil || sourceTZ == nil || day.Year() < -9999 || day.Year() >= 10000 {
		return nil, false
	}
	civil := rollupCivilDate(*day)
	dayStart, startErr := timeutil.ResolveLocalCompatible(civil, sourceTZ)
	dayEnd, endErr := timeutil.ResolveLocalCompatible(civil.AddDate(0, 0, 1), sourceTZ)
	if startErr != nil || endErr != nil || !rollupInstantFits(dayStart) || !rollupInstantFits(dayEnd) || !dayStart.Before(dayEnd) {
		return nil, false
	}
	start, end := dayStart.Unix(), dayEnd.Unix()
	cuts := []int64{start, end}
	for _, cand := range cands {
		for i := range cand.entry.Plan.Schedules {
			sched := &cand.entry.Plan.Schedules[i]
			loc, err := scheduleLocation(sched)
			if err != nil {
				continue
			}
			cuts = rollupOffsetCuts(cuts, start, end, loc)
			for _, period := range sched.Periods {
				startWall, startOK := parseHHMM(period.StartTime)
				endWall, endOK := parseHHMM(period.EndTime)
				if !startOK || !endOK || startWall >= endWall {
					continue
				}
				for date := rollupCivilDate(dayStart.In(loc)); ; {
					if period.Weekdays == nil || slices.Contains(period.Weekdays, shortWeekday[date.Weekday()]) {
						for _, seconds := range [...]int{startWall, endWall} {
							wall := date.Add(time.Duration(seconds) * time.Second)
							for _, instant := range rollupWallInstants(wall, loc) {
								if sec := instant.Unix(); sec > start && sec < end {
									cuts = append(cuts, sec)
								}
							}
						}
					}
					next := date.AddDate(0, 0, 1)
					if next.Year() >= 10000 {
						return nil, false
					}
					nextZero, err := timeutil.ResolveLocalCompatible(next, loc)
					if err != nil || !rollupInstantFits(nextZero) || !nextZero.Before(dayEnd) {
						break
					}
					date = next
				}
			}
		}
	}
	slices.Sort(cuts)
	cuts = slices.Compact(cuts)
	instants := make([]time.Time, 0, len(cuts)-1)
	for i := 1; i < len(cuts); i++ {
		lo, hi := cuts[i-1], cuts[i]
		mid := time.Unix(lo+(hi-lo)/2, 0)
		if rollupInstantFits(mid) {
			instants = append(instants, mid)
		}
	}
	if len(instants) == 0 {
		instants = append(instants, dayStart)
	}
	return instants, true
}

// The baseline also adds offset transition instants themselves, because a
// spring-forward boundary can open or close a real window whose local
// endpoints have shifted by compatibility disambiguation.
func rollupOffsetCuts(cuts []int64, start, end int64, loc *time.Location) []int64 {
	_, prevOffset := time.Unix(start, 0).In(loc).Zone()
	previous := start
	for probe := start + 900; probe < end; probe += 900 {
		_, offset := time.Unix(probe, 0).In(loc).Zone()
		if offset != prevOffset {
			lo, hi := previous, probe
			for hi-lo > 1 {
				mid := lo + (hi-lo)/2
				_, midpointOffset := time.Unix(mid, 0).In(loc).Zone()
				if midpointOffset == prevOffset {
					lo = mid
				} else {
					hi = mid
				}
			}
			if hi > start && hi < end {
				cuts = append(cuts, hi)
			}
			prevOffset = offset
		}
		previous = probe
	}
	return cuts
}

func rollupWallInstants(wall time.Time, loc *time.Location) []time.Time {
	first, err := timeutil.ResolveLocalCompatible(wall, loc)
	if err != nil || !rollupInstantFits(first) {
		return nil
	}
	instants := []time.Time{first}
	// For a fold, compatible returns the earlier occurrence. A second
	// valid inverse occurs only if the following offset retreats and that
	// offset maps the very same civil components back onto itself.
	local := first.In(loc)
	if !rollupSameWall(local, wall) {
		return instants // gap: keep the single compatible instant
	}
	_, next := local.ZoneBounds()
	if next.IsZero() || !next.After(first) {
		return instants
	}
	_, offset := local.Zone()
	_, nextOffset := next.In(loc).Zone()
	if offset <= nextOffset {
		return instants
	}
	second := first.Add(time.Duration(offset-nextOffset) * time.Second)
	if !second.Before(next) && rollupInstantFits(second) && rollupSameWall(second.In(loc), wall) {
		instants = append(instants, second)
	}
	return instants
}

func rollupSameWall(local, wall time.Time) bool {
	y, m, d := local.Date()
	h, minute, sec := local.Clock()
	return time.Date(y, m, d, h, minute, sec, local.Nanosecond(), time.UTC).Equal(wall)
}
