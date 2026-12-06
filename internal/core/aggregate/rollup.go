package aggregate

import (
	"encoding/json"
	"errors"
	"math"
	"time"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

type RollupContribution struct {
	Day, SourceTZ, Model, Source string
	App                          model.AgentKind
	Tokens                       model.TokenCounts
	Requests                     uint64
	SourceCostUSD                *decimal.Decimal
}

type CoveredBucket struct {
	Day, SourceTZ, ModelIdentity string
	App                          model.AgentKind
	Since                        *time.Time
}

type RollupCostParts struct {
	CostUSD                  decimal.Decimal
	UnknownTokens            model.TokenCounts
	HasEstimatedCost         bool
	CacheWriteSplitEstimated bool
	CachePriceZeroEstimated  bool
}

type RollupCoverage struct {
	DetailBuckets                  uint64               `json:"detail_buckets"`
	RollupBuckets                  uint64               `json:"rollup_buckets"`
	CoveredBuckets                 uint64               `json:"covered_buckets"`
	CoveredDetailTokens            model.BigTokenCounts `json:"covered_detail_tokens"`
	UnresolvedBuckets              uint64               `json:"unresolved_buckets"`
	UnresolvedCoveredTokens        model.BigTokenCounts `json:"unresolved_covered_tokens"`
	DetailSelectedBuckets          uint64               `json:"detail_selected_buckets"`
	ConflictKinds                  []string             `json:"conflict_kinds"`
	TimezoneMismatch               *string              `json:"timezone_mismatch,omitempty"`
	RollupsExcludedForInstantRange bool                 `json:"rollups_excluded_for_instant_range"`
	MultiBatchBoundary             *string              `json:"multi_batch_boundary,omitempty"`
	LegacyBoundary                 *string              `json:"legacy_boundary,omitempty"`
}

func (c RollupCoverage) MarshalJSON() ([]byte, error) {
	type wire RollupCoverage
	if c.ConflictKinds == nil {
		c.ConflictKinds = []string{}
	}
	return json.Marshal(wire(c))
}

// RollupSelection is the frozen selection shared by summary and drill views.
// The report builds it once from one consistent history transaction.
type RollupSelection struct {
	Contributions []RollupContribution
	CoveredDetail []CoveredBucket
	Coverage      RollupCoverage
}

// RetainedBytes measures dynamically retained values rather than reading any
// source again. Add it to the session budget with its other frozen components.
func (s RollupSelection) RetainedBytes() (int, error) {
	var count retainedCount
	count.elements(cap(s.Contributions), int(unsafe.Sizeof(RollupContribution{})))
	for _, item := range s.Contributions {
		count.add(len(item.Day), len(item.SourceTZ), len(item.Model), len(item.Source), len(item.App))
		if item.SourceCostUSD != nil {
			count.add(int(unsafe.Sizeof(decimal.Decimal{})), item.SourceCostUSD.HeapBytes())
		}
	}
	count.elements(cap(s.CoveredDetail), int(unsafe.Sizeof(CoveredBucket{})))
	for _, item := range s.CoveredDetail {
		count.add(len(item.Day), len(item.SourceTZ), len(item.ModelIdentity), len(item.App))
		if item.Since != nil {
			count.add(int(unsafe.Sizeof(time.Time{})))
		}
	}
	c := s.Coverage
	count.add(c.CoveredDetailTokens.HeapBytes(), c.UnresolvedCoveredTokens.HeapBytes())
	count.elements(cap(c.ConflictKinds), int(unsafe.Sizeof("")))
	for _, value := range c.ConflictKinds {
		count.add(len(value))
	}
	for _, msg := range []*string{c.TimezoneMismatch, c.MultiBatchBoundary, c.LegacyBoundary} {
		if msg != nil {
			count.add(int(unsafe.Sizeof("")), len(*msg))
		}
	}
	if count.failed {
		return 0, errors.New("日汇总选择保留字节记账溢出")
	}
	return count.total, nil
}

type retainedCount struct {
	total  int
	failed bool
}

func (c *retainedCount) elements(count, size int) {
	if count < 0 || size < 0 || size != 0 && count > math.MaxInt/size {
		c.failed = true
		return
	}
	c.add(count * size)
}

func (c *retainedCount) add(values ...int) {
	for _, v := range values {
		if v < 0 || v > math.MaxInt-c.total {
			c.failed = true
			return
		}
		c.total += v
	}
}
