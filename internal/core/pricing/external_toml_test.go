package pricing

import (
	"strings"
	"testing"
)

func TestExternalPriceRatesKeepOriginalTOMLLiterals(t *testing.T) {
	body := []byte(`model = [
  { prefix = "bare", "in\u0070ut" = 0.1234567890123456789, output = 0.1234567890123456790, segment = [{min_tokens = 0, input = 0xA_F}] },
  { prefix = "quoted", input = "0.1234567890123456789", cache_read = 'same_as_input' },
]
`)
	entries, _, warnings, err := ParseExternal(body)
	if err != nil || len(entries) != 2 || len(warnings) != 0 {
		t.Fatalf("entries=%d warnings=%v err=%v", len(entries), warnings, err)
	}
	bare, quoted := entries[0].Plan, entries[1].Plan
	if bare.Base.Input.Value.String() != "0.1234567890123456789" || bare.Base.Input.Value.Cmp(quoted.Base.Input.Value) != 0 || bare.Base.Output.Value.Cmp(bare.Base.Input.Value) <= 0 {
		t.Fatalf("bare input=%s quoted input=%s bare output=%s", bare.Base.Input.Value, quoted.Base.Input.Value, bare.Base.Output.Value)
	}
	if got := bare.Segments[0].Prices.Input.Value.String(); got != "175" {
		t.Fatalf("radix rate = %s", got)
	}
}

func TestExternalPriceRejectsOnlyTheRowsWithInvalidRates(t *testing.T) {
	body := []byte(`
[[model]]
prefix = "nan"
input = +nan
[[model]]
prefix = "inf"
output = -inf
[[model]]
prefix = "negative"
input = -0.01
[[model]]
prefix = "marker-must-be-an-invalid-table"
input = { __tokenscope_numeric_literal = "1.2" }
[[model]]
prefix = "bad-price-even-with-bad-window"
input = 1
[[model.schedule]]
[[model.schedule.period]]
start_time = "19:00"
end_time = "18:00"
cache_write_5m = +inf
[[model]]
prefix = "valid"
input = 1.2
[[model.schedule]]
[[model.schedule.period]]
start_time = "19:00"
end_time = "18:00"
output = 2.4
[[model_policy]]
prefix = "valid"
cache_read = "same_as_input"
`)
	entries, policies, warnings, err := ParseExternal(body)
	if err != nil || len(entries) != 1 || len(policies) != 1 || len(warnings) != 6 {
		t.Fatalf("entries=%d policies=%d warnings=%v err=%v", len(entries), len(policies), warnings, err)
	}
	if entries[0].Display != "valid" || len(entries[0].Plan.Schedules) != 0 || entries[0].Plan.Base.Input.Value.String() != "1.2" {
		t.Fatalf("valid entry = %+v", entries[0])
	}
	for _, prefix := range []string{"nan", "inf", "negative", "marker-must-be-an-invalid-table", "bad-price-even-with-bad-window", "valid"} {
		if !strings.Contains(strings.Join(warnings, "\n"), "外置条目 "+prefix+" ") && !strings.Contains(strings.Join(warnings, "\n"), "外置条目 "+prefix+":") {
			t.Errorf("missing row diagnostic for %q: %v", prefix, warnings)
		}
	}
}

func TestExternalPriceSchemaAndMalformedTOMLDoNotPartiallyLoad(t *testing.T) {
	for _, body := range []string{
		"[[model]]\nprefix = 'ok'\ninput = 1\n[[model_policy]]\nprefix = 'ok'\ncache_read = 1.9\n",
		"[[model]]\nprefix = 'ok'\ninput = 1__2\n",
		"[[model]]\nprefix = 'ok'\ninput = 1\ninput = '1'\n",
		"[[model]]\nprefix = 'ok'\n[[model.segment]]\ninput = 0.01\n",
		"[[model]]\nPrefix = 'uppercase key is not prefix'\ninput = 0.01\n",
	} {
		entries, _, _, err := ParseExternal([]byte(body))
		if err == nil || len(entries) > 0 {
			t.Errorf("malformed file was partly admitted: entries=%v err=%v\n%s", entries, err, body)
		}
	}
}
