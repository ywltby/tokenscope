package pricing

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

type ModelPolicy struct {
	Prefix                     string
	Channel, Source, CacheRead *string
}

type tomlTable = map[string]any

// ParseExternal validates the whole TOML shape before accepting any entry.
// Semantic rate errors reject their model, while malformed time windows only
// reject the offending schedule once all its rate literals have been checked.
func ParseExternal(body []byte) (entries []Entry, policies []ModelPolicy, warnings []string, err error) {
	prepared, marker := preserveRateLiterals(string(body))
	var root tomlTable
	if _, err := toml.Decode(prepared, &root); err != nil {
		return nil, nil, nil, err
	}
	models, err := tableList(root, "model")
	if err != nil {
		return nil, nil, nil, err
	}
	policyTables, err := tableList(root, "model_policy")
	if err != nil {
		return nil, nil, nil, err
	}
	for _, model := range models {
		if err := validateExternalShape(model, "model"); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, pol := range policyTables {
		if err := validateExternalShape(pol, "model_policy"); err != nil {
			return nil, nil, nil, err
		}
		policies = append(policies, ModelPolicy{Prefix: pol["prefix"].(string), Channel: tableString(pol, "channel"), Source: tableString(pol, "source"), CacheRead: tableString(pol, "cache_read")})
	}
	for _, model := range models {
		display := model["prefix"].(string)
		identity := modelid.Parse(display)
		if identity.IsEmptyKey() {
			warnings = append(warnings, fmt.Sprintf("外置条目 %s 的模型标识归一后为空，已忽略", display))
			continue
		}
		plan, ruleWarnings, err := externalModelPlan(model, marker)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("外置条目 %s 已忽略: %v", display, err))
			continue
		}
		for _, w := range ruleWarnings {
			warnings = append(warnings, fmt.Sprintf("外置条目 %s: %s", display, w))
		}
		entries = append(entries, Entry{Prefix: identity.LeafKey(), Display: display, Plan: plan, Tier: TierExternal})
	}
	return entries, policies, warnings, nil
}

var tomlRateNumber = regexp.MustCompile(`^(?:[+\-]?(?:(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*)?(?:[eE][+\-]?[0-9](?:_?[0-9])*)?|inf|nan)|0x[0-9A-Fa-f](?:_?[0-9A-Fa-f])*|0o[0-7](?:_?[0-7])*|0b[01](?:_?[01])*)$`)

var rateFields = [...]string{"input", "output", "cache_write", "cache_read", "cache_write_5m", "cache_write_1h"}

// preserveRateLiterals substitutes only syntactically valid numbers in
// price-named assignments. TOML still validates tables, duplicate keys,
// non-price types, quoting and escapes. The marker cannot be supplied by
// the original document because every authored assignment key is reserved.
// The rate parser distinguishes these numbers from authored quoted values.
func preserveRateLiterals(src string) (string, string) {
	type span struct{ start, end int }
	var spans []span
	keys := make(map[string]struct{})
	var last string
	for i := 0; i < len(src); {
		switch src[i] {
		case ' ', '\t':
			i++
		case '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			last = ""
		case '\'', '"':
			end := skipTOMLQuote(src, i)
			last, i = src[i:end], end
		case '=':
			key := last
			if strings.HasPrefix(key, "\"") || strings.HasPrefix(key, "'") {
				var decoded tomlTable
				if _, err := toml.Decode(key+" = 0", &decoded); err == nil {
					for s := range decoded {
						key = s
					}
				}
			}
			keys[key] = struct{}{}
			i++
			for _, field := range rateFields {
				if field != key {
					continue
				}
				start := i
				for start < len(src) && (src[start] == ' ' || src[start] == '\t') {
					start++
				}
				end := start
				for end < len(src) && !strings.ContainsRune(" \t\r\n#,]}\"'[{=", rune(src[end])) {
					end++
				}
				if tomlRateNumber.MatchString(src[start:end]) {
					spans = append(spans, span{start, end})
					i = end
				}
				break
			}
			last = ""
		default:
			if !bareTOMLKey(src[i]) {
				last = ""
				i++
				continue
			}
			start := i
			for i < len(src) && bareTOMLKey(src[i]) {
				i++
			}
			last = src[start:i]
		}
	}
	marker := "__tokenscope_numeric_literal"
	for suffix := 1; ; suffix++ {
		if _, exists := keys[marker]; !exists {
			break
		}
		marker = fmt.Sprintf("__tokenscope_numeric_literal_%d", suffix)
	}
	if len(spans) == 0 {
		return src, marker
	}
	var out strings.Builder
	lastEnd := 0
	for _, s := range spans {
		out.WriteString(src[lastEnd:s.start])
		out.WriteString("{ " + marker + " = '")
		out.WriteString(src[s.start:s.end])
		out.WriteString("' }")
		lastEnd = s.end
	}
	out.WriteString(src[lastEnd:])
	return out.String(), marker
}

func bareTOMLKey(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func skipTOMLQuote(src string, start int) int {
	q := src[start]
	multi := start+2 < len(src) && src[start+1] == q && src[start+2] == q
	i := start + 1
	if multi {
		i += 2
	}
	for i < len(src) {
		if q == '"' && src[i] == '\\' && i+1 < len(src) {
			i += 2
			continue
		}
		if src[i] != q {
			i++
			continue
		}
		if !multi {
			return i + 1
		}
		end := i
		for end < len(src) && src[end] == q {
			end++
		}
		if end-i >= 3 {
			return end
		}
		i = end
	}
	return len(src)
}

func tableList(fields tomlTable, key string) ([]tomlTable, error) {
	value, exists := fields[key]
	if !exists {
		return nil, nil
	}
	switch v := value.(type) {
	case []tomlTable:
		return v, nil
	case []any:
		list := make([]tomlTable, 0, len(v))
		for _, item := range v {
			m, ok := item.(tomlTable)
			if !ok {
				return nil, fmt.Errorf("%s 应为表数组", key)
			}
			list = append(list, m)
		}
		return list, nil
	default:
		return nil, fmt.Errorf("%s 应为表数组", key)
	}
}

func stringList(value any) ([]string, bool) {
	switch v := value.(type) {
	case []string:
		return v, true
	case []any:
		list := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			list = append(list, s)
		}
		return list, true
	}
	return nil, false
}

func validateExternalShape(row tomlTable, kind string) error {
	var required, optional, children []string
	switch kind {
	case "model":
		required, optional, children = []string{"prefix"}, []string{"basis", "application"}, []string{"segment", "schedule"}
	case "model_policy":
		required, optional = []string{"prefix"}, []string{"channel", "source", "cache_read"}
	case "segment":
		optional = []string{"label", "basis", "application"}
		for _, key := range []string{"min_tokens", "max_tokens"} {
			if val, exists := row[key]; exists || key == "min_tokens" {
				if n, ok := val.(int64); !ok || n < 0 {
					return fmt.Errorf("%s.%s 应为非负整数", kind, key)
				}
			}
		}
	case "schedule":
		optional, children = []string{"label", "timezone"}, []string{"period", "segment"}
	case "period":
		required = []string{"start_time", "end_time"}
		if value, exists := row["weekdays"]; exists {
			if _, ok := stringList(value); !ok {
				return fmt.Errorf("%s.weekdays 应为字符串数组", kind)
			}
		}
	}
	for _, key := range required {
		if _, ok := row[key].(string); !ok {
			return fmt.Errorf("%s.%s 应为字符串", kind, key)
		}
	}
	for _, key := range optional {
		if value, exists := row[key]; exists {
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s.%s 应为字符串", kind, key)
			}
		}
	}
	for _, key := range children {
		list, err := tableList(row, key)
		if err != nil {
			return fmt.Errorf("%s: %w", kind, err)
		}
		for _, item := range list {
			if err := validateExternalShape(item, key); err != nil {
				return fmt.Errorf("%s: %w", kind, err)
			}
		}
	}
	return nil
}

func tableString(fields tomlTable, key string) *string {
	if s, ok := fields[key].(string); ok {
		return &s
	}
	return nil
}

func externalRate(value any, marker, field string) (RateSpec, error) {
	var rate decimal.Decimal
	var err error
	switch v := value.(type) {
	case nil:
		return RateSpec{}, nil
	case string:
		if v == "same_as_input" {
			if field == "cache_write_5m" || field == "cache_write_1h" {
				return RateSpec{}, fmt.Errorf("缓存写分档价非法（须为有限非负数字；分档不支持 same_as_input）")
			}
			return RateSpec{Kind: RateSameAsInput}, nil
		}
		rate, err = decimal.ParseLegacyInput(v)
	case tomlTable:
		if raw, ok := v[marker].(string); ok && len(v) == 1 {
			rate, err = decimal.ParseRawTOMLNumber(raw)
		} else {
			err = fmt.Errorf("不是价格数字")
		}
	default:
		err = fmt.Errorf("不是价格数字")
	}
	if err != nil {
		return RateSpec{}, fmt.Errorf("分项 %s 价格非法: %w", field, err)
	}
	if rate.IsNegative() || rate.ValidateOutputBounds() != nil {
		return RateSpec{}, fmt.Errorf("分项 %s 价格非法（须为有限非负）: %s", field, rate)
	}
	return FixedRate(rate), nil
}

func externalRates(fields tomlTable, marker string) (PriceRates, error) {
	var spec [len(rateFields)]RateSpec
	for i, field := range rateFields {
		v, err := externalRate(fields[field], marker, field)
		if err != nil {
			return PriceRates{}, err
		}
		spec[i] = v
	}
	rates := PriceRates{Input: spec[0], Output: spec[1], CacheWrite: spec[2], CacheRead: spec[3]}
	if fields[rateFields[4]] != nil || fields[rateFields[5]] != nil {
		rates.CacheWriteTiers = &CacheWriteTiers{FiveMin: spec[4], OneHour: spec[5]}
	}
	return rates, nil
}

func externalBasisApplication(fields tomlTable) (*PricingBasis, *PricingApplication, error) {
	if v := tableString(fields, "basis"); v != nil && *v != "prompt_tokens" {
		return nil, nil, fmt.Errorf("不支持的 basis: %q（当前支持 prompt_tokens）", *v)
	}
	if v := tableString(fields, "application"); v != nil && *v != "whole_request" {
		return nil, nil, fmt.Errorf("不支持的 application: %q（当前支持 whole_request）", *v)
	}
	basis, application := PricingBasis("prompt_tokens"), PricingApplication("whole_request")
	return &basis, &application, nil
}

func externalSegments(rows []tomlTable, marker string) ([]PriceSegment, error) {
	var segments []PriceSegment
	for _, row := range rows {
		if _, _, err := externalBasisApplication(row); err != nil {
			return nil, err
		}
		rates, err := externalRates(row, marker)
		if err != nil {
			return nil, err
		}
		segment := PriceSegment{Label: tableString(row, "label"), MinTokens: uint64(row["min_tokens"].(int64)), Prices: rates}
		if n, exists := row["max_tokens"].(int64); exists {
			max := uint64(n)
			segment.MaxTokens = &max
		}
		segments = append(segments, segment)
	}
	return segments, nil
}

func externalModelPlan(row tomlTable, marker string) (PricePlan, []string, error) {
	basis, application, err := externalBasisApplication(row)
	if err != nil {
		return PricePlan{}, nil, err
	}
	base, err := externalRates(row, marker)
	if err != nil {
		return PricePlan{}, nil, err
	}
	schedules, _ := tableList(row, "schedule")
	for _, rule := range schedules {
		if _, err := externalRates(rule, marker); err != nil {
			return PricePlan{}, nil, err
		}
		for _, key := range []string{"period", "segment"} {
			children, _ := tableList(rule, key)
			for _, child := range children {
				if _, err := externalRates(child, marker); err != nil {
					return PricePlan{}, nil, err
				}
			}
		}
	}
	segments, _ := tableList(row, "segment")
	group, err := externalSegments(segments, marker)
	if err != nil {
		return PricePlan{}, nil, err
	}
	plan := PricePlan{Basis: basis, Application: application, Base: base, Segments: group}
	var warnings []string
	for _, rule := range schedules {
		schedule, err := externalSchedule(rule, marker)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		plan.Schedules = append(plan.Schedules, schedule)
	}
	if err := ValidatePricePlan(&plan); err != nil {
		return PricePlan{}, nil, err
	}
	return plan, warnings, nil
}

func externalSchedule(row tomlTable, marker string) (PriceSchedule, error) {
	schedule := PriceSchedule{Label: tableString(row, "label"), Timezone: tableString(row, "timezone")}
	if _, err := scheduleLocation(&schedule); err != nil {
		return PriceSchedule{}, fmt.Errorf("时间规则时区非法 %q: %w", *schedule.Timezone, err)
	}
	periods, _ := tableList(row, "period")
	for _, period := range periods {
		startText, endText := period["start_time"].(string), period["end_time"].(string)
		start, ok := parseHHMM(startText)
		if !ok {
			return PriceSchedule{}, fmt.Errorf("时间窗 start_time 非法: %q", startText)
		}
		end, ok := parseHHMM(endText)
		if !ok {
			return PriceSchedule{}, fmt.Errorf("时间窗 end_time 非法: %q", endText)
		}
		if start >= end {
			return PriceSchedule{}, fmt.Errorf("时间窗 [%s, %s) 非法（须 start < end，同日窗口）", startText, endText)
		}
		days, _ := stringList(period["weekdays"])
		for i, day := range days {
			var err error
			days[i], err = normalizeWeekday(day)
			if err != nil {
				return PriceSchedule{}, err
			}
		}
		rates, err := externalRates(period, marker)
		if err != nil {
			return PriceSchedule{}, err
		}
		schedule.Periods = append(schedule.Periods, SchedulePeriod{StartTime: startText, EndTime: endText, Weekdays: days, Prices: rates})
	}
	segments, _ := tableList(row, "segment")
	var err error
	schedule.Segments, err = externalSegments(segments, marker)
	if err != nil {
		return PriceSchedule{}, err
	}
	schedule.Prices, err = externalRates(row, marker)
	if err != nil {
		return PriceSchedule{}, err
	}
	check := func(r *PriceRates) error {
		if comp := sameAsInputViolation(r); comp != "" {
			return fmt.Errorf("时间规则分项 %s 不支持 same_as_input（当前仅 cache_read 可声明沿用输入价）", comp)
		}
		return nil
	}
	if err := check(&schedule.Prices); err != nil {
		return PriceSchedule{}, err
	}
	for i := range schedule.Periods {
		if err := check(&schedule.Periods[i].Prices); err != nil {
			return PriceSchedule{}, err
		}
	}
	for i := range schedule.Segments {
		if err := check(&schedule.Segments[i].Prices); err != nil {
			return PriceSchedule{}, err
		}
	}
	if err := validateSegmentRules(schedule.Segments); err != nil {
		return PriceSchedule{}, err
	}
	return schedule, nil
}
