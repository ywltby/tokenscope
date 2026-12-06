package pricing

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portTableRow(t *testing.T, p *Pricing, raw, source string) PricingEntry {
	t.Helper()
	for _, row := range p.Entries() {
		if row.Prefix == raw && row.Source == source {
			return row
		}
	}
	t.Fatalf("price view missing %s/%s", raw, source)
	return PricingEntry{}
}

func portTableJSON(t *testing.T, obj any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func portFixedViewPrice(t *testing.T, r RateSpec, want string) {
	t.Helper()
	if r.Kind != RateFixed || r.Value.String() != want {
		t.Fatalf("rate=%+v want fixed %s", r, want)
	}
}

// pricing_view_contract.rs:44,188,288. Test view JSON separately from actual
// estimate, where same_as_input must use each resolved rate layer.
func TestPortPriceViewNestedRatesAndSameAsInput(t *testing.T) {
	const body = "[[model]]\nprefix='full'\ninput=2.0\noutput=1.0\ncache_write=0.0\ncache_read='same_as_input'\n[[model]]\nprefix='partial'\ninput=2.0\n[[model]]\nprefix='dep2'\n[[model_policy]]\nprefix='dep2'\ncache_read='same_as_input'\n[[model]]\nprefix='seg'\ninput=1.0\noutput=1.0\ncache_read='same_as_input'\n[[model.segment]]\nlabel='大请求'\nmin_tokens=1000000\ninput=3.0\noutput=3.0\n[[model]]\nprefix='sched'\ninput=1.0\noutput=1.0\n[[model.schedule]]\nlabel='峰谷'\ntimezone='UTC'\ninput=0.5\noutput=0.5\n[[model.schedule.period]]\nstart_time='00:00'\nend_time='08:00'\ninput=0.2\noutput=0.2\n"
	p := portLoadN18(t, body)
	full := portTableRow(t, p, "full", "外置")
	portFixedViewPrice(t, full.Input, "2")
	portFixedViewPrice(t, full.Output, "1")
	portFixedViewPrice(t, full.CacheWrite, "0")
	if full.BaseIncomplete || full.CacheRead.Kind != RateSameAsInput {
		t.Fatalf("known source collapsed tri-state: %+v", full)
	}
	wire := portTableJSON(t, full)
	if wire["cache_read"] != "same_as_input" || wire["cache_write"] != "0" {
		t.Fatalf("full wire=%v", wire)
	}
	partial := portTableRow(t, p, "partial", "外置")
	portFixedViewPrice(t, partial.Input, "2")
	if !partial.BaseIncomplete || !partial.Output.IsUnknown() || !partial.CacheRead.IsUnknown() || !partial.CacheWrite.IsUnknown() {
		t.Fatalf("partial wire row=%+v", partial)
	}
	fields := portTableJSON(t, partial)
	if output, ok := fields["output"]; !ok || output != nil || fields["base_incomplete"] != true {
		t.Fatalf("partial wire field contract=%v", fields)
	}
	if _, old := fields["incomplete"]; old {
		t.Fatal("legacy view key still serialized")
	}
	dep := portTableRow(t, p, "dep2", "外置")
	if !dep.BaseIncomplete || !dep.Input.IsUnknown() || dep.CacheRead.Kind != RateSameAsInput {
		t.Fatalf("unresolved dependent input should still carry same_as_input, not be free: %+v", dep)
	}
	at := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		model, price, amount string
		input, read          uint64
		kind                 RateKind
		complete             bool
	}{
		{"seg", "1", "0.75", 500_000, 250_000, RateSameAsInput, true},
		{"seg", "3", "9", 2_000_000, 1_000_000, RateSameAsInput, true},
		{"dep2", "", "0", 100, 50, RateUnknown, false},
	} {
		e := p.Estimate(tc.model, model.TokenCounts{Input: tc.input, CacheRead: tc.read}, at)
		coreWant(t, e, tc.amount, tc.model, MatchFull, tc.complete)
		var cr CostLine
		for _, line := range e.Lines {
			if line.Kind == CostCacheRead {
				cr = line
			}
		}
		price := ""
		if cr.UnitPrice != nil {
			price = cr.UnitPrice.String()
		}
		if cr.Tokens != tc.read || cr.RateKind != tc.kind || price != tc.price ||
			(tc.model == "dep2" && (e.Unknown.CacheRead != 50 || e.Unknown.Input != 100)) {
			t.Fatalf("resolved breakdown=%+v, quote=%+v", cr, e)
		}
	}
	eachPrice := func(view any, input, cache string) {
		t.Helper()
		rate := portTableJSON(t, view)["prices"].(map[string]any)
		if v, ok := rate[cache]; !ok || v != nil || rate["input"] != input {
			t.Fatalf("tier lost rate contract: %+v", rate)
		}
	}
	segment := portTableRow(t, p, "seg", "外置")
	if len(segment.Segments) != 1 || !segment.HasTieredPricing {
		t.Fatal("missing view segment")
	}
	eachPrice(segment.Segments[0], "3", "cache_read")
	schedule := portTableRow(t, p, "sched", "外置")
	if len(schedule.Schedules) != 1 || !schedule.HasTieredPricing || len(schedule.Schedules[0].Periods) != 1 {
		t.Fatalf("bad nested view shape: %+v", schedule)
	}
	eachPrice(schedule.Schedules[0], "0.5", "cache_read")
	eachPrice(schedule.Schedules[0].Periods[0], "0.2", "cache_write")
}

// pricing_view_contract.rs:121,348. Same-leaf OpenRouter comparison
// admits exact decimal numeric rates, leaves missing cells null and preserves
// zero and tiered override metadata independently of application cost.
func TestPortPriceViewNumericComparisonsPreserveAllRateStates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	md, or := filepath.Join(root, "pricing-modelsdev.json"), filepath.Join(root, "pricing-openrouter.json")
	portWritePriceFile(t, md, `{"v":3,"synced_at":"t","entries":[{"id":"zenmux/mix","input":1.0,"output":2.0},{"id":"solo/model","input":1.0,"output":2.0},{"id":"vendor/tiny-n","name":"Tiny","input":1.0,"output":2.0},{"id":"vendor/zero-n","name":"Zero","input":1.0,"output":2.0},{"id":"vendor/miss-n","name":"Missing","input":1.0,"output":2.0}]}`)
	portWritePriceFile(t, or, `{"v":2,"synced_at":"t","entries":[{"id":"zenmux/mix","prompt":0.000003,"completion":0.000006},{"id":"vendor/tiny-n","name":"Tiny OR","prompt":3e-7,"completion":1.5e-6,"cache_read":3e-8,"cache_write":3.75e-6,"overrides":[{"min_prompt_tokens":272000,"prompt":6e-7,"completion":3e-6}]},{"id":"vendor/zero-n","name":"Zero OR","prompt":0,"completion":0,"cache_read":0,"cache_write":0},{"id":"vendor/miss-n","name":"Missing OR","prompt":1e-6}]}`)
	o := Load(SourcePaths{ModelsDev: md, OpenRouter: or})
	if len(o.Warnings()) != 0 {
		t.Fatalf("price view fixture not admitted: %v", o.Warnings())
	}
	for _, tc := range []struct{ raw, input, output, read, write string }{
		{"zenmux/mix", "3", "6", "", ""},
		{"vendor/tiny-n", "0.3", "1.5", "0.03", "3.75"},
		{"vendor/zero-n", "0", "0", "0", "0"},
		{"vendor/miss-n", "1", "", "", ""},
	} {
		row := portTableRow(t, o.Pricing, tc.raw, "models.dev")
		if row.OpenRouter == nil {
			t.Fatalf("missing trusted comparison: %+v", row)
		}
		q := row.OpenRouter
		cells := []RateSpec{q.Input, q.Output, q.CacheRead, q.CacheWrite}
		wire := portTableJSON(t, row)["openrouter"].(map[string]any)
		for i, want := range []string{tc.input, tc.output, tc.read, tc.write} {
			key := []string{"input", "output", "cache_read", "cache_write"}[i]
			if want != "" {
				portFixedViewPrice(t, cells[i], want)
			} else {
				if v, ok := wire[key]; !ok || v != nil || !cells[i].IsUnknown() {
					t.Fatalf("missing %s became price: %+v", key, wire)
				}
			}
		}
	}
	solo := portTableRow(t, o.Pricing, "solo/model", "models.dev")
	if solo.OpenRouter != nil {
		t.Fatalf("invented comparison source: %+v", solo)
	}
	override := portTableRow(t, o.Pricing, "vendor/tiny-n", "OpenRouter")
	if !override.HasTieredPricing || len(override.Segments) != 1 || override.Segments[0].MinTokens != 272000 {
		t.Fatalf("numeric provider override not published: %+v", override)
	}
	portFixedViewPrice(t, override.Segments[0].Prices.Input, "0.6")
	portFixedViewPrice(t, override.Segments[0].Prices.Output, "3")
}
