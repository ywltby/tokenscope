package bigint_test

import (
	"encoding/json"
	"math"
	"math/big"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

func number(t *testing.T, text string) bigint.BigUint {
	t.Helper()
	n, err := bigint.Parse(text)
	if err != nil {
		t.Fatalf("Parse(%q): %v", text, err)
	}
	return n
}

func TestBigUintSmallPathAndPromotion(t *testing.T) {
	small, one := bigint.FromUint64(40), bigint.FromUint64(1)
	var result bigint.BigUint
	if got := testing.AllocsPerRun(100, func() { result = small.Add(one) }); got != 0 {
		t.Fatalf("short addition allocated %g times", got)
	}
	if n, ok := result.Uint64(); !ok || n != 41 || result.HeapBytes() != 0 {
		t.Fatalf("unexpected short result %v, heap %d", result, result.HeapBytes())
	}

	top := bigint.FromUint64(math.MaxUint64)
	large := top.Add(one)
	if large.String() != "18446744073709551616" || large.HeapBytes() <= 0 {
		t.Fatalf("large result %v, heap %d", large, large.HeapBytes())
	}
	if _, ok := large.Uint64(); ok {
		t.Fatal("promoted number fit uint64")
	}
	back, ok := large.Sub(one)
	if !ok || back.Cmp(top) != 0 || back.HeapBytes() != 0 {
		t.Fatalf("not normalized after subtraction: %v", back)
	}
	if _, ok := one.Sub(large); ok {
		t.Fatal("unsigned underflow accepted")
	}
	if top.String() != "18446744073709551615" || large.String() != "18446744073709551616" {
		t.Fatal("arithmetic mutated an existing value")
	}
}

func TestBigUintParseAndOracle(t *testing.T) {
	a := number(t, "00012345678901234567890123456789012345678901234567890")
	b := number(t, "4350793495230957019721905021205414871872")
	for _, invalid := range []string{"", "-1", "+1", " 1", " 0 ", "12a", "1e2", "2.0", "１２"} {
		if _, err := bigint.Parse(invalid); err == nil {
			t.Errorf("Parse(%q) accepted", invalid)
		}
	}
	if a.DecimalDigits() != len(a.String()) || number(t, "0000").String() != "0" {
		t.Fatal("normalized decimal digits incorrect")
	}
	toBig := func(n bigint.BigUint) *big.Int {
		got, ok := new(big.Int).SetString(n.String(), 10)
		if !ok {
			t.Fatal("bad decimal formatting", n)
		}
		return got
	}
	product := a.Mul(b)
	want := new(big.Int).Mul(toBig(a), toBig(b)).String()
	if product.String() != want {
		t.Fatalf("exact product %v != %s", product, want)
	}
	q, remainder, ok := product.Add(bigint.FromUint64(7)).QuoRem(b)
	if !ok || q.Cmp(a) != 0 || remainder.String() != "7" {
		t.Fatalf("quotient=%v remainder=%v ok=%v", q, remainder, ok)
	}
	if _, _, ok = a.QuoRem(bigint.BigUint{}); ok {
		t.Fatal("division by zero accepted")
	}
	normalized, shift := a.MulPow10(145).StripTrailingDecimalZeros()
	if normalized.String()+"0" != a.String() || shift != 146 {
		t.Fatalf("strip trailing zeroes=(%v,%d), expected one input zero + 145", normalized, shift)
	}
	clone := a.BigInt()
	clone.SetInt64(1)
	if a.Cmp(bigint.FromUint64(1)) <= 0 {
		t.Fatal("exported math/big.Int aliases its immutable source")
	}
}

func TestBigUintJSONSafeIntegerBoundary(t *testing.T) {
	for _, tt := range []struct{ value, wire string }{
		{"0", "0"}, {"9007199254740990", "9007199254740990"},
		{"9007199254740991", "9007199254740991"},
		{"9007199254740992", `"9007199254740992"`},
		{"18446744073709551615", `"18446744073709551615"`},
		{"18446744073709551616", `"18446744073709551616"`},
	} {
		n := number(t, tt.value)
		encoded, err := json.Marshal(n)
		if err != nil || string(encoded) != tt.wire {
			t.Fatalf("json(%s)=%s: %v", tt.value, encoded, err)
		}
		var read bigint.BigUint
		if err := json.Unmarshal(encoded, &read); err != nil || read.Cmp(n) != 0 {
			t.Fatalf("roundtrip(%s)=%s: %v", tt.value, read, err)
		}
	}
	var read bigint.BigUint
	if err := json.Unmarshal([]byte("18446744073709551615"), &read); err != nil ||
		read.String() != "18446744073709551615" {
		t.Fatalf("legacy raw u64 boundary: %v, %v", read, err)
	}
	for _, invalid := range []string{"-0", "18446744073709551616", "3.0", "1e2", "null", `"-1"`, `"+1"`} {
		if json.Unmarshal([]byte(invalid), &read) == nil {
			t.Errorf("JSON %s accepted", invalid)
		}
	}
}
