package pricing

import (
	"math"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// requestRates resolves a single candidate path. Cache-write tier evidence
// stays at its original layer even when the four aggregate rates fall back.
func requestRates(plan *PricePlan, basis uint64, rule *timeRule) (PriceRates, *PriceSegment, *CacheWriteTiers, bool) {
	segments := plan.Segments
	var layers []*PriceRates
	if rule != nil {
		if len(rule.schedule.Segments) != 0 {
			segments = rule.schedule.Segments
		}
		if rule.period != nil {
			layers = append(layers, &rule.period.Prices)
		}
		layers = append(layers, &rule.schedule.Prices)
	}
	segment := selectSegmentIn(segments, basis)
	if segment != nil {
		layers = append([]*PriceRates{&segment.Prices}, layers...)
	}
	layers = append(layers, &plan.Base)
	rates := plan.Base
	everDeclared := false
	for i := len(layers) - 1; i >= 0; i-- {
		layer := layers[i]
		rates.Input = layer.Input.orExplicit(rates.Input)
		rates.Output = layer.Output.orExplicit(rates.Output)
		rates.CacheWrite = layer.CacheWrite.orExplicit(rates.CacheWrite)
		rates.CacheRead = layer.CacheRead.orExplicit(rates.CacheRead)
		everDeclared = everDeclared || layer.CacheWriteTiers != nil
	}
	rates.CacheWriteTiers = nil
	if everDeclared {
		for _, layer := range layers {
			if layer.CacheWriteTiers != nil {
				rates.CacheWriteTiers = layer.CacheWriteTiers
				break
			}
			if !layer.CacheWrite.IsUnknown() {
				// A higher aggregate write-price override invalidates lower
				// split rates. Never mix one tier from here with the other
				// from another pricing layer.
				break
			}
		}
	}
	return rates, segment, rates.CacheWriteTiers, everDeclared
}

func estimateEntry(e *Entry, basis uint64, tokens model.TokenCounts, rule *timeRule) CostEstimate {
	plan := &e.Plan
	rates, segment, tiers, splitDeclared := requestRates(plan, basis, rule)
	planBasis := plan.Basis
	if planBasis == nil {
		prompt := PromptTokens
		planBasis = &prompt
	}
	est := CostEstimate{Complete: true, BasisValue: basis, Basis: planBasis, Lines: make([]CostLine, 0, 5)}
	if segment != nil {
		est.SegmentLabel = segment.Label
	}

	input := rates.Input.direct()
	online := e.Tier == TierModelsDev || e.Tier == TierOpenRouter
	resolve := func(spec RateSpec, cacheRead, assumeZero bool) (*decimal.Decimal, RateKind) {
		switch {
		case spec.Kind == RateFixed:
			return spec.direct(), RateFixed
		case spec.Kind == RateSameAsInput && cacheRead && input != nil:
			return input, RateSameAsInput
		case spec.IsUnknown() && online && assumeZero:
			return new(decimal.Decimal), RateAssumedZero
		default:
			return nil, RateUnknown
		}
	}
	add := func(kind CostLineKind, amount uint64, price *decimal.Decimal, rateKind RateKind, unknown *uint64) bool {
		return pushCostLine(&est, kind, amount, price, rateKind, unknown)
	}
	in, inKind := resolve(rates.Input, false, false)
	add(CostInput, tokens.Input, in, inKind, &est.Unknown.Input)
	out, outKind := resolve(rates.Output, false, false)
	add(CostOutput, tokens.Output, out, outKind, &est.Unknown.Output)

	switch {
	case tokens.CacheWriteSplitKnown && tokens.CacheWrite > 0 && tiers != nil:
		five, fiveKind := resolve(tiers.FiveMin, false, false)
		add(CostCacheWrite5m, tokens.CacheWrite5m, five, fiveKind, &est.Unknown.CacheWrite)
		one, oneKind := resolve(tiers.OneHour, false, false)
		add(CostCacheWrite1h, tokens.CacheWrite1h, one, oneKind, &est.Unknown.CacheWrite)
	case tokens.CacheWriteSplitKnown && tokens.CacheWrite > 0:
		var price *decimal.Decimal
		kind := RateUnknown
		if rates.CacheWrite.Kind != RateFixed && online {
			price, kind = new(decimal.Decimal), RateAssumedZero
		}
		add(CostCacheWrite, tokens.CacheWrite, price, kind, &est.Unknown.CacheWrite)
	default:
		write, writeKind := resolve(rates.CacheWrite, false, tokens.CacheWrite > 0)
		priced := add(CostCacheWrite, tokens.CacheWrite, write, writeKind, &est.Unknown.CacheWrite)
		if splitDeclared && tokens.CacheWrite > 0 && priced {
			est.CacheWriteSplitEstimated, est.Complete = true, false
		}
	}
	read, readKind := resolve(rates.CacheRead, true, tokens.CacheRead > 0)
	add(CostCacheRead, tokens.CacheRead, read, readKind, &est.Unknown.CacheRead)
	return est
}

func pushCostLine(est *CostEstimate, kind CostLineKind, amount uint64, price *decimal.Decimal, rateKind RateKind, unknown *uint64) bool {
	line := CostLine{Kind: kind, Tokens: amount, UnitPrice: price, RateKind: rateKind}
	if price != nil {
		subtotal, err := decimal.FromUint64(amount).CheckedMulScaled(*price, -6)
		if err == nil && subtotal.ValidateOutputBounds() == nil {
			sum, err := est.Cost.CheckedAdd(subtotal)
			if err == nil && sum.ValidateOutputBounds() == nil {
				est.Cost = sum
				line.Subtotal = subtotal
				line.Priced = true
			}
		}
		line.Overflow = !line.Priced
	} else {
		line.RateKind = RateUnknown
	}
	if amount > 0 {
		if !line.Priced {
			est.Complete = false
			sum, err := model.CheckedAddU64(*unknown, amount)
			if err != nil {
				sum = math.MaxUint64
			}
			*unknown = sum
		}
		if line.RateKind == RateAssumedZero {
			est.CachePriceZeroEstimated, est.Complete = true, false
		}
	}
	est.Lines = append(est.Lines, line)
	return line.Priced
}
