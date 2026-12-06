package decimal_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/decimal"
)

func input(t *testing.T, s string) decimal.Decimal {
	t.Helper()
	value, err := decimal.ParseInput(s)
	if err != nil {
		t.Fatalf("ParseInput(%q): %v", s, err)
	}
	return value
}

func stored(t *testing.T, s string) decimal.Decimal {
	t.Helper()
	value, err := decimal.ParseStored(s)
	if err != nil {
		t.Fatalf("ParseStored(%q): %v", s, err)
	}
	return value
}

func TestExactRawInputsAndCanonicalOutput(t *testing.T) {
	a, err := decimal.ParseRawJSONNumber("0.1234567890123456789")
	if err != nil {
		t.Fatal(err)
	}
	b, err := decimal.ParseRawJSONNumber("0.1234567890123456790")
	if err != nil || a.Cmp(b) >= 0 {
		t.Fatalf("adjacent exact source inputs collapsed: %v %v: %v", a, b, err)
	}
	for txt, expected := range map[string]string{
		"1_000.5": "1000.5", "+1_000.500_00e-2": "10.005", "0xF_F": "255", "0o7_7": "63",
		"0b10_01": "9", "9e-324": "9e-324", "0.1234567890123456789": "0.1234567890123456789",
		"0.1234567890123456790": "0.123456789012345679",
	} {
		got, err := decimal.ParseRawTOMLNumber(txt)
		if err != nil || got.String() != expected {
			t.Fatalf("toml %q = %v, %v; want %s", txt, got, err, expected)
		}
	}
	for _, invalid := range []string{"+1", " 1", "01", ".5", "2.", `"1"`, "true", "null", "{}"} {
		if _, err := decimal.ParseRawJSONNumber(invalid); err == nil {
			t.Errorf("raw JSON accepted %q", invalid)
		}
	}
	for _, invalid := range []string{"3__0", "1e_2", "0x_F", "0x10000000000000000", "1e-325"} {
		if _, err := decimal.ParseRawTOMLNumber(invalid); err == nil {
			t.Errorf("raw TOML accepted %q", invalid)
		}
	}
	for txt, want := range map[string]string{
		"0": "0", "-0.000": "0", "+0e-5": "0", ".5": "0.5", "002.": "2", "12144.500": "12144.5",
		"1.2300e-20": "1.23e-20", "1e-6": "0.000001", "1e-7": "1e-7",
		"1e20": "100000000000000000000", "1e21": "1e21", "-1.2e21": "-1.2e21",
	} {
		if got := input(t, txt).String(); got != want {
			t.Errorf("canonical(%s)=%s want %s", txt, got, want)
		}
	}
	for _, invalid := range []string{"", "inf", "-Inf", "NaN", " 1 ", ".", "1e", "1e-+2", "1e2.3"} {
		if _, err := decimal.ParseInput(invalid); err == nil {
			t.Errorf("input accepted %q", invalid)
		}
	}
	for raw, want := range map[string]string{"5e-324": "5e-324", `"1.1e1000"`: "1.1e1000", `"+012.30"`: "12.3"} {
		var v decimal.Decimal
		if err := json.Unmarshal([]byte(raw), &v); err != nil || v.String() != want {
			t.Fatalf("persisted %s=%s: %v", raw, v, err)
		}
		wire, err := json.Marshal(v)
		if err != nil || string(wire) != "\""+want+"\"" {
			t.Fatalf("json(%s)=%s: %v", want, wire, err)
		}
	}
}

func TestFourBoundsAndOrderIndependence(t *testing.T) {
	for _, good := range []string{"1e308", "1e-308", strings.Repeat("1", 128), strings.Repeat("0", 4095) + "1"} {
		input(t, good)
	}
	for _, bad := range []string{"1e309", "1e-309", strings.Repeat("1", 129), strings.Repeat("0", 4096) + "1"} {
		if _, err := decimal.ParseInput(bad); !errors.Is(err, decimal.ErrOutOfBounds) {
			t.Errorf("input %q: expected bounds error, got %v", bad[:min(24, len(bad))], err)
		}
	}
	if _, err := decimal.ParseRawTOMLNumber("1." + strings.Repeat("1", 127) + "e-324"); err != nil {
		t.Fatalf("legacy min significance should accept LSB -451: %v", err)
	}
	for _, legacy := range []string{"1." + strings.Repeat("1", 128) + "e-324", "1e-325"} {
		if _, err := decimal.ParseRawTOMLNumber(legacy); !errors.Is(err, decimal.ErrOutOfBounds) {
			t.Errorf("legacy input %q: %v", legacy, err)
		}
	}
	for _, tc := range []struct{ a, b, want, intermediate string }{
		{"5e999", "1e999", "1.1e1000", "1.1e1000"},
		{"5e1000", "1e1000", "", "1.1e1001"},
	} {
		a, b := stored(t, tc.a), stored(t, tc.b)
		for _, operands := range [][3]decimal.Decimal{{a, a, b}, {a, b, a}, {b, a, a}} {
			xy, e1 := operands[0].CheckedAdd(operands[1])
			xyz, e2 := xy.CheckedAdd(operands[2])
			yz, e3 := operands[1].CheckedAdd(operands[2])
			x_yz, e4 := operands[0].CheckedAdd(yz)
			if errors.Join(e1, e2, e3, e4) != nil || xyz.Cmp(x_yz) != 0 || xyz.String() != tc.intermediate {
				t.Fatalf("sum %v: %s, %s; errors %v", operands, xyz, x_yz, errors.Join(e1, e2, e3, e4))
			}
			if e5 := xyz.ValidateOutputBounds(); (tc.want == "" && !errors.Is(e5, decimal.ErrOutOfBounds)) || (tc.want != "" && e5 != nil) {
				t.Fatalf("output bound %s, want %s: %v", xyz, tc.want, e5)
			}
		}
	}
	highest, e := input(t, "1e308").CheckedMulPow10(716)
	if e != nil {
		t.Fatal(e)
	}
	lowest, e := input(t, "1e-308").CheckedMulPow10(-716)
	if e != nil {
		t.Fatal(e)
	}
	both, e := highest.CheckedAdd(lowest)
	if e != nil {
		t.Fatal(e)
	}
	diff, e := both.CheckedSub(highest)
	if e != nil || diff.Cmp(lowest) != 0 {
		t.Fatalf("2049 decimal digits lost: %v, %v", diff, e)
	}
	if _, e = highest.CheckedMulPow10(1); !errors.Is(e, decimal.ErrOutOfBounds) {
		t.Fatal("exceeded highest intermediate", e)
	}
	if _, e = lowest.CheckedMulPow10(-1); !errors.Is(e, decimal.ErrOutOfBounds) {
		t.Fatal("exceeded lowest intermediate", e)
	}
}

func TestExactArithmeticAndLegacyRounding(t *testing.T) {
	for _, tc := range []struct{ a, b, add, sub, mul string }{
		{"0.1", "0.2", "0.3", "-0.1", "0.02"},
		{"-0.25", "0.004", "-0.246", "-0.254", "-0.001"},
		{"1.0000000000000000001", "1", "2.0000000000000000001", "1e-19", "1.0000000000000000001"},
	} {
		a, b := input(t, tc.a), input(t, tc.b)
		add, e := a.CheckedAdd(b)
		sub, e2 := a.CheckedSub(b)
		mul, e3 := a.CheckedMul(b)
		if errors.Join(e, e2, e3) != nil || add.String() != tc.add || sub.String() != tc.sub || mul.String() != tc.mul {
			t.Fatalf("exact result: %s %s %s %v", add, sub, mul, errors.Join(e, e2, e3))
		}
	}
	rate, err := input(t, "0.00000014").CheckedMulPow10(6)
	if err != nil || rate.String() != "0.14" {
		t.Fatalf("per-M rate %v: %v", rate, err)
	}
	if input(t, "0.0144").HeapBytes() != 0 || input(t, "0.1234567890123456789012345").HeapBytes() <= 0 {
		t.Fatal("decimal heap accounting disagrees with bigint distinction")
	}
	for txt, want := range map[string]string{
		"12144.004567890123456789": "12144.004567890124",
		"562949953421312.25":       "562949953421312.3",
		"-562949953421312.25":      "-562949953421312.3",
		"-1e-1000":                 "-0",
	} {
		if got, ok := stored(t, txt).ToLegacyF64String(); !ok || got != want {
			t.Errorf("legacy %s=%q, %v; want %q", txt, got, ok, want)
		}
	}
	if got, ok := stored(t, "1e1000").ToLegacyF64String(); ok {
		t.Errorf("legacy conversion permitted infinity: %s", got)
	}
}

func TestBigRatOneThirdAndScale(t *testing.T) {
	one := decimal.RatFromDecimal(input(t, "1"))
	three := decimal.RatFromDecimal(input(t, "3"))
	third, err := one.Div(three)
	if err != nil {
		t.Fatal(err)
	}
	twoThirds := third.Add(third)
	if third.Cmp(twoThirds) >= 0 || twoThirds.Add(third).Cmp(one) != 0 ||
		third.Mul(three).Cmp(one) != 0 || one.Sub(twoThirds).Cmp(third) != 0 ||
		!third.Sub(twoThirds).IsNegative() || !third.Sub(third).IsZero() {
		t.Fatal("lost exact rational semantics")
	}
	if _, err = third.Div(decimal.BigRat{}); err == nil {
		t.Fatal("division by zero accepted")
	}
	got, err := decimal.RatFromScaledInteger(input(t, "0.1234567890123456789"), -19)
	if err != nil || got.Cmp(decimal.RatFromDecimal(input(t, "1234567890123456789"))) != 0 {
		t.Fatalf("lost exact shared-scale integer: %v", err)
	}
	if _, err = decimal.RatFromScaledInteger(input(t, "1"), 1); err == nil {
		t.Fatal("negative shift accepted")
	}
}

func TestInputAndPersistenceRoutesAndScaledProduct(t *testing.T) {
	if _, err := decimal.FromRawJSON(`"5e-324"`); !errors.Is(err, decimal.ErrOutOfBounds) {
		t.Fatalf("online JSON must use strict input bounds: %v", err)
	}
	if got, err := decimal.FromRawJSON(" \t\r\n\"+012.30\" "); err != nil || got.String() != "12.3" {
		t.Fatalf("quoted JSON amount: %v, %v", got, err)
	}
	if got, err := decimal.ParseStoredJSONNumber("5e-324"); err != nil || got.String() != "5e-324" {
		t.Fatalf("legacy snapshot amount: %v, %v", got, err)
	}
	if got, err := decimal.ParseLegacyInput("9e-324"); err != nil || got.String() != "9e-324" {
		t.Fatalf("legacy source amount: %v, %v", got, err)
	}
	if got, err := input(t, "1e308").CheckedMulScaled(decimal.FromUint64(1_000_000), -6); err != nil || got.String() != "1e308" {
		t.Fatalf("scaled result: %v, %v", got, err)
	}
	if got := decimal.FromInt64(-1 << 63).String(); got != "-9223372036854775808" {
		t.Fatalf("MinInt64 construction: %s", got)
	}
}
