package ccsimport

import "github.com/ywltby/tokenscope/internal/core/model"

type CoverageClass uint8

const (
	CoverageDetailCovers CoverageClass = iota
	CoverageRollupSupplements
	CoverageUnresolved
)

type CoverageConflict string

const (
	CrossedTokenBuckets   CoverageConflict = "crossed_token_buckets"
	OpposedRequestsTokens CoverageConflict = "opposed_requests_tokens"
)

// ClassifyCoverage compares the snapshot portion of one already aggregated
// detail bucket with the matching rollup bucket. Post-snapshot requests are
// deliberately excluded by the caller. A tie keeps request detail.
func ClassifyCoverage(detailRequests uint64, detail model.BigTokenCounts, rollupRequests uint64, rollup model.BigTokenCounts) (CoverageClass, CoverageConflict) {
	var higher, lower bool
	for _, order := range [...]int{detail.Input.Cmp(rollup.Input), detail.Output.Cmp(rollup.Output),
		detail.CacheWrite.Cmp(rollup.CacheWrite), detail.CacheRead.Cmp(rollup.CacheRead)} {
		higher, lower = higher || order > 0, lower || order < 0
	}
	switch {
	case detailRequests >= rollupRequests && !lower:
		return CoverageDetailCovers, ""
	case detailRequests <= rollupRequests && !higher:
		return CoverageRollupSupplements, ""
	case higher && lower:
		return CoverageUnresolved, CrossedTokenBuckets
	default:
		return CoverageUnresolved, OpposedRequestsTokens
	}
}
