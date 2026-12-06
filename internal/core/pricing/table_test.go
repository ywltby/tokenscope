package pricing

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPricingTableUsesOneDeterministicComparisonQuote(t *testing.T) {
	p := New()
	one, two := coreRate(t, "1"), coreRate(t, "2")
	coreAdd(p, "zulu/model-x", TierOpenRouter, PriceRates{Input: two, Output: two})
	p.AddEntry(Entry{Display: "alpha/model-x", Tier: TierOpenRouter, Name: coreText("Alpha"), Plan: PricePlan{Base: PriceRates{Output: one}}})
	p.AddEntry(Entry{Display: "origin/Model.X", Tier: TierExternal, Name: coreText("Local"), Plan: PricePlan{
		Base: PriceRates{Input: one, Output: one, CacheRead: RateSpec{Kind: RateSameAsInput}, CacheWrite: coreRate(t, "0")},
		Segments: []PriceSegment{{Label: coreText("large"), Prices: PriceRates{
			CacheWriteTiers: &CacheWriteTiers{FiveMin: one},
		}}},
		Schedules: []PriceSchedule{{Periods: []SchedulePeriod{{StartTime: "09:00", EndTime: "10:00", Weekdays: []string{"mon"}}}}},
	}})
	coreAdd(p, "other", TierModelsDev, PriceRates{CacheRead: RateSpec{Kind: RateSameAsInput}})
	if p.ExternalCount() != 1 || p.ModelsDevCount() != 1 || p.OpenRouterCount() != 2 {
		t.Fatal("source counts must include admitted incomplete entries")
	}
	entries := p.Entries()
	if len(entries) != 4 {
		t.Fatalf("unexpected price table size %d", len(entries))
	}
	find := func(rows []PricingEntry, prefix string) PricingEntry {
		t.Helper()
		for _, e := range rows {
			if e.Prefix == prefix {
				return e
			}
		}
		t.Fatalf("missing table entry %q", prefix)
		return PricingEntry{}
	}
	e := find(entries, "origin/Model.X")
	if e.BaseIncomplete || !e.HasTieredPricing || e.Source != "外置" || e.Channel == nil || *e.Channel != "origin" ||
		e.OpenRouter == nil || e.OpenRouter.Name == nil || *e.OpenRouter.Name != "Alpha" ||
		!e.OpenRouter.Input.IsUnknown() || e.OpenRouter.Output.Value.Cmp(one.Value) != 0 {
		t.Fatalf("local/contrast table row = %+v", e)
	}
	other := find(entries, "other")
	if !other.BaseIncomplete || other.HasTieredPricing || other.Source != "models.dev" || other.OpenRouter != nil {
		t.Fatalf("missing prices were concealed: %+v", other)
	}
	data, err := json.Marshal(e)
	if err != nil || !strings.Contains(string(data), "\"cache_read\":\"same_as_input\"") ||
		!strings.Contains(string(data), "\"cache_write\":\"0\"") ||
		!strings.Contains(string(data), "\"openrouter\":{\"input\":null,\"output\":\"1\"") {
		t.Fatalf("view wire lost exact rate states: %s, %v", data, err)
	}

	*e.Name = "changed snapshot"
	*e.Segments[0].Label = "changed snapshot"
	e.Segments[0].Prices.CacheWriteTiers.FiveMin = two
	e.Schedules[0].Periods[0].Weekdays[0] = "sun"
	a := find(p.Entries(), "origin/Model.X")
	if *a.Name != "Local" || *a.Segments[0].Label != "large" ||
		a.Segments[0].Prices.CacheWriteTiers.FiveMin.Value.Cmp(one.Value) != 0 ||
		a.Schedules[0].Periods[0].Weekdays[0] != "mon" {
		t.Fatalf("view snapshot caller changed live pricing: %+v", a)
	}
}
