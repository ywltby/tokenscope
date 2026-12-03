package pricing

import (
	"errors"
	"math"
	"unsafe"
)

var errRetainedOverflow = errors.New("计价表的内存计量溢出")

type retainedCount struct {
	total int
	err   error
}

func (n *retainedCount) add(size int) {
	if n.err != nil {
		return
	}
	if size < 0 || size > math.MaxInt-n.total {
		n.err = errRetainedOverflow
		return
	}
	n.total += size
}

func (n *retainedCount) slots(count, size int) {
	if size > 0 && count > math.MaxInt/size {
		n.err = errRetainedOverflow
		return
	}
	n.add(count * size)
}

func (n *retainedCount) optionalText(value *string) {
	if value != nil {
		n.add(int(unsafe.Sizeof(*value)))
		n.add(len(*value))
	}
}

func (n *retainedCount) priceRates(r *PriceRates) {
	for _, spec := range [...]RateSpec{r.Input, r.Output, r.CacheWrite, r.CacheRead} {
		if spec.Kind == RateFixed {
			n.add(spec.Value.HeapBytes())
		}
	}
	if tiers := r.CacheWriteTiers; tiers != nil {
		n.add(int(unsafe.Sizeof(*tiers)))
		for _, spec := range [...]RateSpec{tiers.FiveMin, tiers.OneHour} {
			if spec.Kind == RateFixed {
				n.add(spec.Value.HeapBytes())
			}
		}
	}
}

func (n *retainedCount) segments(segments []PriceSegment) {
	n.slots(cap(segments), int(unsafe.Sizeof(PriceSegment{})))
	for i := range segments {
		s := &segments[i]
		n.optionalText(s.Label)
		if s.MaxTokens != nil {
			n.add(int(unsafe.Sizeof(*s.MaxTokens)))
		}
		n.priceRates(&s.Prices)
	}
}

func (n *retainedCount) plan(p *PricePlan) {
	n.priceRates(&p.Base)
	if p.Basis != nil {
		n.add(int(unsafe.Sizeof(*p.Basis)))
		n.add(len(*p.Basis))
	}
	if p.Application != nil {
		n.add(int(unsafe.Sizeof(*p.Application)))
		n.add(len(*p.Application))
	}
	n.segments(p.Segments)
	n.slots(cap(p.Schedules), int(unsafe.Sizeof(PriceSchedule{})))
	for i := range p.Schedules {
		s := &p.Schedules[i]
		n.optionalText(s.Label)
		n.optionalText(s.Timezone)
		n.priceRates(&s.Prices)
		n.segments(s.Segments)
		n.slots(cap(s.Periods), int(unsafe.Sizeof(SchedulePeriod{})))
		for i := range s.Periods {
			period := &s.Periods[i]
			n.optionalText(period.Label)
			n.add(len(period.StartTime))
			n.add(len(period.EndTime))
			n.slots(cap(period.Weekdays), int(unsafe.Sizeof(period.StartTime)))
			for _, weekday := range period.Weekdays {
				n.add(len(weekday))
			}
			n.priceRates(&period.Prices)
		}
	}
}

// RetainedBytes accounts for the frozen pricer and every fixed Decimal
// coefficient reachable from it, including split tiers nested in schedules.
// Shared backing data is charged per retained use, conservatively.
func (p *Pricing) RetainedBytes() (int, error) {
	var n retainedCount
	if p.byPrefix != nil {
		// Go does not expose map capacity, so charge a bucket allowance
		// per live prefix in addition to a small-map allocation.
		n.add(256)
		n.slots(len(p.byPrefix), 128)
	}
	for key, entries := range p.byPrefix {
		n.add(len(key))
		n.slots(cap(entries), int(unsafe.Sizeof((*Entry)(nil))))
		for _, entry := range entries {
			n.add(int(unsafe.Sizeof(*entry)))
			n.add(len(entry.Prefix))
			n.add(len(entry.Display))
			n.optionalText(entry.Name)
			n.plan(&entry.Plan)
		}
	}
	statsBytes, err := p.stats.RetainedBytes()
	if err != nil {
		return 0, err
	}
	n.add(statsBytes)
	coverageBytes, err := p.coverage.RetainedBytes()
	if err != nil {
		return 0, err
	}
	n.add(coverageBytes)
	if p.catalog != nil {
		size := p.catalog.RetainedBytes()
		if size > uint64(math.MaxInt) {
			return 0, errRetainedOverflow
		}
		n.add(int(size))
	}
	if n.err != nil {
		return 0, n.err
	}
	return n.total, nil
}
