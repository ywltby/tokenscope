package pricing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/ywltby/tokenscope/internal/core/decimal"
)

type RateKind string

const (
	RateUnknown     RateKind = "unknown"
	RateFixed       RateKind = "fixed"
	RateSameAsInput RateKind = "same_as_input"
	RateAssumedZero RateKind = "assumed_zero"
)

// RateSpec is a source declaration. Its zero value is an unknown price.
// AssumedZero is only a result of evaluating online prices, not a declaration.
type RateSpec struct {
	Kind  RateKind
	Value decimal.Decimal
}

func FixedRate(value decimal.Decimal) RateSpec { return RateSpec{Kind: RateFixed, Value: value} }

func (r RateSpec) IsUnknown() bool { return r.Kind == "" || r.Kind == RateUnknown }

func (r RateSpec) direct() *decimal.Decimal {
	if r.Kind != RateFixed {
		return nil
	}
	return &r.Value
}

func (r RateSpec) orExplicit(fallback RateSpec) RateSpec {
	if r.IsUnknown() {
		return fallback
	}
	return r
}

func (r RateSpec) MarshalJSON() ([]byte, error) {
	switch r.Kind {
	case "", RateUnknown:
		return []byte("null"), nil
	case RateFixed:
		return r.Value.MarshalJSON()
	case RateSameAsInput:
		return []byte("\"same_as_input\""), nil
	default:
		return nil, fmt.Errorf("unsupported source rate kind %q", r.Kind)
	}
}

func (r *RateSpec) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	switch {
	case bytes.Equal(raw, []byte("null")):
		*r = RateSpec{}
		return nil
	case len(raw) > 0 && raw[0] == '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		if s == "same_as_input" {
			*r = RateSpec{Kind: RateSameAsInput}
			return nil
		}
		d, err := decimal.ParseStored(s)
		if err == nil {
			*r = FixedRate(d)
		}
		return err
	default:
		d, err := decimal.ParseStoredJSONNumber(string(raw))
		if err == nil {
			*r = FixedRate(d)
		}
		return err
	}
}

type CacheWriteTiers struct {
	FiveMin RateSpec `json:"five_min"`
	OneHour RateSpec `json:"one_hour"`
}

type PriceRates struct {
	Input           RateSpec         `json:"input"`
	Output          RateSpec         `json:"output"`
	CacheWrite      RateSpec         `json:"cache_write"`
	CacheRead       RateSpec         `json:"cache_read"`
	CacheWriteTiers *CacheWriteTiers `json:"cache_write_tiers,omitempty"`
}

func fixedOrUnknown(value *decimal.Decimal) RateSpec {
	if value == nil {
		return RateSpec{}
	}
	return FixedRate(*value)
}

func PriceRatesFromOptions(input, output, write, read *decimal.Decimal) PriceRates {
	return PriceRates{Input: fixedOrUnknown(input), Output: fixedOrUnknown(output),
		CacheWrite: fixedOrUnknown(write), CacheRead: fixedOrUnknown(read)}
}

type PricingBasis string

const (
	PromptTokens PricingBasis = "prompt_tokens"
	InputTokens  PricingBasis = "input_tokens"
	OutputTokens PricingBasis = "output_tokens"
	TotalTokens  PricingBasis = "total_tokens"
)

type PricingApplication string

const WholeRequest PricingApplication = "whole_request"

type PriceSegment struct {
	Label     *string    `json:"label,omitempty"`
	MinTokens uint64     `json:"min_tokens"`
	MaxTokens *uint64    `json:"max_tokens"`
	Prices    PriceRates `json:"prices"`
}

type PricePlan struct {
	Basis       *PricingBasis       `json:"basis"`
	Application *PricingApplication `json:"application"`
	Base        PriceRates          `json:"base"`
	Segments    []PriceSegment      `json:"segments,omitempty"`
	Schedules   []PriceSchedule     `json:"schedules,omitempty"`
}

type PriceSchedule struct {
	Label    *string          `json:"label,omitempty"`
	Timezone *string          `json:"timezone,omitempty"`
	Periods  []SchedulePeriod `json:"periods,omitempty"`
	Prices   PriceRates       `json:"prices"`
	Segments []PriceSegment   `json:"segments,omitempty"`
}

type SchedulePeriod struct {
	Label     *string    `json:"label,omitempty"`
	StartTime string     `json:"start_time"`
	EndTime   string     `json:"end_time"`
	Weekdays  []string   `json:"weekdays,omitzero"`
	Prices    PriceRates `json:"prices"`
}

func validRateValue(v decimal.Decimal) bool {
	return !v.IsNegative() && v.ValidateOutputBounds() == nil
}

func invalidRate(r *PriceRates) (string, *decimal.Decimal) {
	for _, item := range []struct {
		name string
		spec *RateSpec
	}{{"input", &r.Input}, {"output", &r.Output}, {"cache_write", &r.CacheWrite}, {"cache_read", &r.CacheRead}} {
		if item.spec.Kind == RateFixed && !validRateValue(item.spec.Value) {
			return item.name, &item.spec.Value
		}
	}
	return "", nil
}

func ratesTiersInvalid(r *PriceRates) bool {
	if r.CacheWriteTiers == nil {
		return false
	}
	for _, r := range []RateSpec{r.CacheWriteTiers.FiveMin, r.CacheWriteTiers.OneHour} {
		if !r.IsUnknown() && (r.Kind != RateFixed || !validRateValue(r.Value)) {
			return true
		}
	}
	return false
}

func pricePlanInvalid(plan *PricePlan) bool {
	invalid := func(r *PriceRates) bool {
		_, value := invalidRate(r)
		return value != nil || ratesTiersInvalid(r)
	}
	if invalid(&plan.Base) {
		return true
	}
	for i := range plan.Segments {
		if invalid(&plan.Segments[i].Prices) {
			return true
		}
	}
	for i := range plan.Schedules {
		sched := &plan.Schedules[i]
		if invalid(&sched.Prices) {
			return true
		}
		for i := range sched.Periods {
			if invalid(&sched.Periods[i].Prices) {
				return true
			}
		}
		for i := range sched.Segments {
			if invalid(&sched.Segments[i].Prices) {
				return true
			}
		}
	}
	return false
}

func validateSegmentRules(segments []PriceSegment) error {
	for i, s := range segments {
		if s.MaxTokens != nil && *s.MaxTokens <= s.MinTokens {
			return fmt.Errorf("分段 %d: max_tokens(Some(%d)) 必须大于 min_tokens(%d)", i, *s.MaxTokens, s.MinTokens)
		}
		if i == 0 {
			continue
		}
		prior := segments[i-1].MaxTokens
		if prior == nil {
			return fmt.Errorf("分段 %d: 上一分段无上限，其后不允许再有分段", i)
		}
		if s.MinTokens < *prior {
			return fmt.Errorf("分段 %d: min_tokens(%d) 与上一分段重叠（上一段上限 %d）", i, s.MinTokens, *prior)
		}
		if s.MinTokens > *prior {
			return fmt.Errorf("分段 %d: min_tokens(%d) 与上一分段上限 %d 存在空洞", i, s.MinTokens, *prior)
		}
	}
	return nil
}

func validateRateGroup(name string, rates *PriceRates) error {
	if comp, value := invalidRate(rates); value != nil {
		return fmt.Errorf("%s 分项 %s 价格非法（须为有限非负）: %s", name, comp, value)
	}
	if comp := sameAsInputViolation(rates); comp != "" {
		return fmt.Errorf("%s 分项 %s 不支持 same_as_input（当前仅 cache_read 可声明沿用输入价）", name, comp)
	}
	return nil
}

func sameAsInputViolation(rates *PriceRates) string {
	for _, item := range []struct {
		name string
		spec RateSpec
	}{{"input", rates.Input}, {"output", rates.Output}, {"cache_write", rates.CacheWrite}} {
		if item.spec.Kind == RateSameAsInput {
			return item.name
		}
	}
	return ""
}

// ValidatePricePlan checks the base and contiguous segments. Schedule rules
// are validated separately by the source that admits them.
func ValidatePricePlan(plan *PricePlan) error {
	if err := validateRateGroup("base", &plan.Base); err != nil {
		return err
	}
	for i := range plan.Segments {
		if err := validateRateGroup("分段 "+strconv.Itoa(i), &plan.Segments[i].Prices); err != nil {
			return err
		}
	}
	return validateSegmentRules(plan.Segments)
}

func selectSegmentIn(segments []PriceSegment, basis uint64) *PriceSegment {
	for i := range segments {
		s := &segments[i]
		if basis >= s.MinTokens && (s.MaxTokens == nil || basis < *s.MaxTokens) {
			return s
		}
	}
	return nil
}

func ratesDeclared(r *PriceRates) bool {
	return !r.Input.IsUnknown() || !r.Output.IsUnknown() || !r.CacheWrite.IsUnknown() ||
		!r.CacheRead.IsUnknown() || r.CacheWriteTiers != nil
}

// DeriveAnthropicTiers preserves explicit tiers first. Without explicit
// declarations, only the official channel's own exact 1.25x write price can
// prove the 5-minute and 1-hour rates. Callers pass USD per million tokens.
func DeriveAnthropicTiers(provider string, input, write, five, one *decimal.Decimal) *CacheWriteTiers {
	if five != nil || one != nil {
		return &CacheWriteTiers{FiveMin: fixedOrUnknown(five), OneHour: fixedOrUnknown(one)}
	}
	if provider != "anthropic" || input == nil || write == nil || input.IsZero() || input.IsNegative() {
		return nil
	}
	multiplier, _ := decimal.ParseInput("1.25")
	expected, err := input.CheckedMul(multiplier)
	if err != nil || write.Cmp(expected) != 0 {
		return nil
	}
	oneHour, err := input.CheckedMul(decimal.FromUint64(2))
	if err != nil || !validRateValue(oneHour) {
		return nil
	}
	return &CacheWriteTiers{FiveMin: FixedRate(*write), OneHour: FixedRate(oneHour)}
}
