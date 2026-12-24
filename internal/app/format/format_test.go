package format_test

import (
	"math"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/format"
)

func TestMoneyExactAndUnit(t *testing.T) {
	cases := map[string]string{
		"0.3":                      "$0.3",
		"12144":                    "$12,144",
		"12144.50000":              "$12,144.5",
		"45232.998123456789012345": "$45,232.998123456789012345",
		"1e-8":                     "$1e-8",
		"5e-7":                     "$5e-7",
		"1e-6":                     "$0.000001",
		"9.99e20":                  "$999,000,000,000,000,000,000",
		"1.2300e21":                "$1.23e+21",
		"12e+999":                  "$1.2e+1000",
		"+.010":                    "$0.01",
		"\ufeff-05.1200E2\u3000":   "-$512",
		"0":                        "$0.00",
		"0.00":                     "$0.00",
		"-0":                       "$0.00",
		"+000e-42":                 "$0.00",
		"-0e-9999999999999999999":  "$0.00",
	}
	for _, scenario := range []format.MoneyScenario{format.Exact, format.Unit} {
		for raw, want := range cases {
			if got := format.Money(raw, scenario); got != want {
				t.Errorf("Money(%q, %q) = %q, want %q", raw, scenario, got, want)
			}
		}
	}
}

func TestMoneySummaryAndRequestRoundHalfUp(t *testing.T) {
	cases := map[string]string{
		"1.005":                      "$1.01",
		"1.00499999999999999999":     "$1.00",
		"1.00500000000000000001":     "$1.01",
		"-1.005":                     "-$1.01",
		"999.995":                    "$1,000.00",
		"-1234567.89":                "-$1,234,567.89",
		"45232.998":                  "$45,233.00",
		"0.99995":                    "$1.0000",
		"0.001000":                   "$0.0010",
		"0.0009995":                  "$0.001000",
		"0.000000995":                "$0.000001",
		"0.0000004999":               "$5.00e-7",
		"0.0000005000":               "$0.000001",
		"9.995e-9":                   "$1.00e-8",
		"1e-8":                       "$1.00e-8",
		"-1e-8":                      "-$1.00e-8",
		"1234567890123456789012.345": "$1,234,567,890,123,456,789,012.35",
		"12.5":                       "$12.50",
		"0.0126":                     "$0.0126",
		"0":                          "$0.00",
	}
	for _, scenario := range []format.MoneyScenario{format.Summary, format.Request} {
		for raw, want := range cases {
			if got := format.Money(raw, scenario); got != want {
				t.Errorf("Money(%q, %q) = %q, want %q", raw, scenario, got, want)
			}
		}
	}
}

func TestMoneyPopoverRoundsCostsOnly(t *testing.T) {
	for _, tc := range []struct{ raw, amount, result string }{
		{"36904.05543584144", "$36,904.0554", "≈ $36,904.0554"},
		{"24760.05182734384", "$24,760.0518", "≈ $24,760.0518"},
		{"12144.0036084976", "$12,144.0036", "≈ $12,144.0036"},
		{"1.00500000", "$1.0050", "= $1.0050"},
		{"1.0000499999999999999", "$1.0000", "≈ $1.0000"},
		{"1.00005", "$1.0001", "≈ $1.0001"},
		{"999999999999999999.99995", "$1,000,000,000,000,000,000.0000", "≈ $1,000,000,000,000,000,000.0000"},
		{"-0.99995", "-$1.0000", "≈ -$1.0000"},
		{"5e-5", "$0.0001", "≈ $0.0001"},
		{"0.00004999999", "<$0.0001", "<$0.0001"},
		{"-7e-9", ">-$0.0001", ">-$0.0001"},
		{"-0", "$0.0000", "= $0.0000"},
		{"", "未知", "未知"},
	} {
		if got := format.Money(tc.raw, format.Popover); got != tc.amount {
			t.Errorf("popover %q = %q, want %q", tc.raw, got, tc.amount)
		}
		if got := format.Money(tc.raw, format.FormulaResult); got != tc.result {
			t.Errorf("formula %q = %q, want %q", tc.raw, got, tc.result)
		}
	}
}

func TestMoneyInvalidIsLocalizedUnknown(t *testing.T) {
	for _, raw := range []string{"", " ", "0x10", "NaN", "1e", "+Infinity", "2 USD", "١٢", "9e1001", "1e-1001", "1e9999999999999999999", strings.Repeat("0", 4097)} {
		if got := format.Money(raw, format.Exact); got != "未知" {
			t.Errorf("Money input length %d = %q, want Chinese unknown", len(raw), got)
		}
		if got := format.Money(raw, format.Unit, "en"); got != "Unknown" {
			t.Errorf("Money input length %d = %q, want English unknown", len(raw), got)
		}
	}
}

func TestSummaryTokenUnit(t *testing.T) {
	cases := []struct{ raw, locale, want string }{
		{"0", "zh-Hans", "tokens"},
		{"9999", "zh-CN", "tokens"},
		{"10000", "zh-Hans", "≈ 1.00 万 tokens"},
		{"1234567", "zh-Hans", "≈ 123.46 万 tokens"},
		{"99999949", "zh-Hans", "≈ 9,999.99 万 tokens"},
		{"99999950", "zh-Hans", "≈ 1.00 亿 tokens"},
		{"999999499999", "zh-Hans", "≈ 9,999.99 亿 tokens"},
		{"999999500000", "zh-Hans", "≈ 1.00 万亿 tokens"},
		{"9999994999999999", "zh-Hans", "≈ 9,999.99 万亿 tokens"},
		{"9999995000000000", "zh-Hans", "≈ 1.00 × 10¹⁶ tokens"},
		{"99995000000000000", "zh-Hans", "≈ 1.00 × 10¹⁷ tokens"},
		{"123456789012345678901234567890", "zh-Hans", "≈ 1.23 × 10²⁹ tokens"},
		{"1" + strings.Repeat("0", 400), "zh-Hans", "≈ 1.00 × 10⁴⁰⁰ tokens"},
		{"999", "en", "tokens"},
		{"1000", "en-US", "≈ 1.00K tokens"},
		{"999994", "en", "≈ 999.99K tokens"},
		{"999995", "en", "≈ 1.00M tokens"},
		{"999994999", "en", "≈ 999.99M tokens"},
		{"999995000", "en", "≈ 1.00B tokens"},
		{"999994999999", "en", "≈ 999.99B tokens"},
		{"999995000000", "en", "≈ 1.00T tokens"},
		{"999994999999999", "en", "≈ 999.99T tokens"},
		{"999995000000000", "en", "≈ 1.00 × 10¹⁵ tokens"},
		{"  -000999995 ", "en", "≈ -1.00M tokens"},
		{"not-a-number", "en", "tokens"},
		{"+10000", "en", "tokens"},
	}
	for _, tc := range cases {
		if got := format.SummaryTokenUnit(tc.raw, tc.locale); got != tc.want {
			t.Errorf("SummaryTokenUnit(%q, %q) = %q, want %q", tc.raw, tc.locale, got, tc.want)
		}
	}
}

func TestExactIntegerGroupingAndLegendTokens(t *testing.T) {
	if got := format.GroupDecimalInteger("184467440737095516159999"); got != "184,467,440,737,095,516,159,999" {
		t.Fatalf("grouped arbitrary-precision input = %s", got)
	}
	for _, tc := range []struct{ raw, locale, want string }{
		{"0", "zh-Hans", "0 tokens"},
		{"5234", "zh-Hans", "5,234 tokens"},
		{"999", "en", "999 tokens"},
		{"1000", "en", "≈ 1.00K tokens"},
		{"10000", "zh-Hans", "≈ 1.00 万 tokens"},
	} {
		if got := format.LegendTokens(tc.raw, tc.locale); got != tc.want {
			t.Errorf("LegendTokens(%q, %q) = %q, want %q", tc.raw, tc.locale, got, tc.want)
		}
	}
}

func TestCompactTokenAxis(t *testing.T) {
	cases := []struct {
		value        float64
		scale        int
		locale, want string
	}{
		{0, 0, "zh-Hans", "0"},
		{500, 0, "zh-Hans", "500"},
		{1234.5, 0, "zh-Hans", "1,234.5"},
		{-12340000, 0, "zh-Hans", "-1,234万"},
		{123456000000, 0, "zh-Hans", "1,234.6亿"},
		{50_000, 0, "zh-Hans", "5万"},
		{65_000, 0, "zh-Hans", "7万"},
		{-150_000_000, 0, "zh-Hans", "-1.5亿"},
		{1_000_000_000_000, 0, "zh-Hans", "1万亿"},
		{1e16, 0, "zh-Hans", "1 × 10¹⁶"},
		{1.24e16, 0, "zh-Hans", "1.2 × 10¹⁶"},
		{9.99e16, 0, "zh-Hans", "1 × 10¹⁷"},
		{1.25, 16, "zh-Hans", "1.3 × 10¹⁶"},
		{1.5e290, 20, "zh-Hans", "1.5 × 10³¹⁰"},
		{2e-20, 21, "zh-Hans", "20"},
		{5e-17, 21, "zh-Hans", "5万"},
		{2e-305, 310, "zh-Hans", "20万"},
		{math.NaN(), 0, "zh-Hans", "NaN"},
		{math.Inf(-1), 0, "zh-Hans", "-Infinity"},
		{500, 0, "en", "500"},
		{50_000, 0, "en", "50K"},
		{1_500_000, 0, "en", "1.5M"},
		{1_250, 0, "en", "1.3K"},
		{2_000_000_000, 0, "en", "2B"},
		{1_500_000_000_000, 0, "en", "1.5T"},
		{1e15, 0, "en", "1 × 10¹⁵"},
		{9.99e15, 0, "en", "1 × 10¹⁶"},
		{1.5e290, 20, "en", "1.5 × 10³¹⁰"},
		{2e-305, 310, "en", "200K"},
		{1e-7, 0, "en", "1e-7"},
		{1e-6, 0, "en", "0.000001"},
		{math.Inf(1), 0, "en", "Infinity"},
	}
	for _, tc := range cases {
		if got := format.CompactTokenAxis(tc.value, tc.scale, tc.locale); got != tc.want {
			t.Errorf("CompactTokenAxis(%v, %d, %q) = %q, want %q", tc.value, tc.scale, tc.locale, got, tc.want)
		}
	}
}
