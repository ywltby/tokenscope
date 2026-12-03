// Package decimal holds exact decimal amounts and rational pricing intermediates.
package decimal

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

const MaxTextBytes = 4096

var (
	ErrInvalid     = errors.New("非法的十进制数")
	ErrOutOfBounds = errors.New("十进制数超出支持范围")
)

type bounds struct {
	msb, lsb int32
	digits   int
}

const minLegacyMSB int32 = -324

var (
	inputBounds        = bounds{308, -308, 128}
	legacyInputBounds  = bounds{308, minLegacyMSB - 127, 128}
	intermediateBounds = bounds{1024, -1024, 2049}
	outputBounds       = bounds{1000, -1000, 2001}
)

func (b bounds) check(lsb int64, digits int) error {
	if lsb < int64(b.lsb) || digits > b.digits || lsb+int64(digits)-1 > int64(b.msb) {
		return ErrOutOfBounds
	}
	return nil
}

// Decimal is an immutable signed coefficient × 10^exp10. The coefficient of a
// nonzero value has no trailing decimal zeros. The zero value represents zero.
type Decimal struct {
	neg   bool
	coeff bigint.BigUint
	exp10 int32
}

func FromBigUint(value bigint.BigUint) Decimal {
	coeff, zeros := value.StripTrailingDecimalZeros()
	return Decimal{coeff: coeff, exp10: int32(zeros)}
}

func FromUint64(value uint64) Decimal {
	return FromBigUint(bigint.FromUint64(value))
}

func FromInt64(value int64) Decimal {
	if value >= 0 {
		return FromUint64(uint64(value))
	}
	// Taking the magnitude through (value + 1) also handles MinInt64.
	d := FromUint64(uint64(-(value + 1)) + 1)
	d.neg = true
	return d
}

func (d Decimal) IsZero() bool     { return d.coeff.IsZero() }
func (d Decimal) IsNegative() bool { return d.neg }
func (d Decimal) HeapBytes() int   { return d.coeff.HeapBytes() }
func (d Decimal) LSBExp10() int32  { return d.exp10 }

// MSBExp10 returns zero for zero, not a mathematical magnitude for zero.
func (d Decimal) MSBExp10() int32 {
	if d.IsZero() {
		return 0
	}
	return d.exp10 + int32(d.coeff.DecimalDigits()-1)
}

// ParseInput parses an external decimal string without performing float conversion.
func ParseInput(text string) (Decimal, error) {
	return parse(text, inputBounds, false)
}

// ParseLegacyInput additionally covers values in the old f64 subnormal range.
func ParseLegacyInput(text string) (Decimal, error) {
	d, err := parse(text, legacyInputBounds, false)
	if err != nil {
		return Decimal{}, err
	}
	if !d.IsZero() && d.MSBExp10() < minLegacyMSB {
		return Decimal{}, ErrOutOfBounds
	}
	return d, nil
}

// ParseStored reads an amount already persisted under the output bounds.
func ParseStored(text string) (Decimal, error) {
	return parse(text, outputBounds, false)
}

// ParseStoredJSONNumber reads a legacy bare number from a persisted snapshot.
func ParseStoredJSONNumber(text string) (Decimal, error) {
	return parse(text, outputBounds, true)
}

// ParseRawJSONNumber parses the strict JSON numeric lexeme, not a string value.
func ParseRawJSONNumber(text string) (Decimal, error) {
	return parse(text, inputBounds, true)
}

// FromRawJSON reads a JSON numeric lexeme or numeric string under input bounds.
func FromRawJSON(text string) (Decimal, error) {
	return parseJSON(text, inputBounds)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func digitsOnly(s string) bool {
	for i := range len(s) {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

func validSeparatedDigits(text string, isDigit func(byte) bool) bool {
	for i := range len(text) {
		if text[i] == '_' {
			if i == 0 || i == len(text)-1 || !isDigit(text[i-1]) || !isDigit(text[i+1]) {
				return false
			}
		} else if !isDigit(text[i]) {
			return false
		}
	}
	return true
}

// ParseRawTOMLNumber reads the original numeric token. Validated underscores
// and legacy fixed-width radix integers are the only TOML-specific handling.
func ParseRawTOMLNumber(text string) (Decimal, error) {
	if len(text) > MaxTextBytes {
		return Decimal{}, ErrOutOfBounds
	}
	for _, base := range [...]struct {
		prefix string
		radix  byte
	}{{"0x", 16}, {"0o", 8}, {"0b", 2}} {
		digits, ok := strings.CutPrefix(text, base.prefix)
		if !ok {
			continue
		}
		valid := func(c byte) bool {
			if isDigit(c) {
				return c-'0' < base.radix
			}
			return base.radix == 16 && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F')
		}
		if !validSeparatedDigits(digits, valid) {
			return Decimal{}, ErrInvalid
		}
		value, err := strconv.ParseUint(strings.ReplaceAll(digits, "_", ""), int(base.radix), 64)
		if err != nil {
			return Decimal{}, ErrInvalid
		}
		return FromUint64(value), nil
	}
	if strings.Contains(text, "_") {
		for i := range len(text) {
			if text[i] == '_' && (i == 0 || i == len(text)-1 || !isDigit(text[i-1]) || !isDigit(text[i+1])) {
				return Decimal{}, ErrInvalid
			}
		}
		text = strings.ReplaceAll(text, "_", "")
	}
	return ParseLegacyInput(text)
}

func parseJSON(text string, b bounds) (Decimal, error) {
	text = strings.Trim(text, " \r\n\t")
	if len(text) > MaxTextBytes {
		return Decimal{}, ErrOutOfBounds
	}
	if strings.HasPrefix(text, "\"") {
		var value string
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return Decimal{}, ErrInvalid
		}
		return parse(value, b, false)
	}
	return parse(text, b, true)
}

func parse(text string, b bounds, rawJSON bool) (Decimal, error) {
	if len(text) > MaxTextBytes {
		return Decimal{}, ErrOutOfBounds
	}
	unsigned, neg := strings.CutPrefix(text, "-")
	if !neg && !rawJSON {
		unsigned, _ = strings.CutPrefix(text, "+")
	}
	exponent := int64(0)
	if i := strings.IndexAny(unsigned, "eE"); i >= 0 {
		var err error
		exponent, err = strconv.ParseInt(unsigned[i+1:], 10, 32)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return Decimal{}, ErrOutOfBounds
			}
			return Decimal{}, ErrInvalid
		}
		unsigned = unsigned[:i]
	}
	whole, fractional, dot := strings.Cut(unsigned, ".")
	if (whole == "" && fractional == "") || !digitsOnly(whole) || !digitsOnly(fractional) ||
		rawJSON && (whole == "" || len(whole) > 1 && whole[0] == '0' || dot && fractional == "") {
		return Decimal{}, ErrInvalid
	}
	digits := strings.TrimLeft(whole+fractional, "0")
	if digits == "" {
		return Decimal{}, nil
	}
	coeffText := strings.TrimRight(digits, "0")
	exp10 := exponent - int64(len(fractional)) + int64(len(digits)-len(coeffText))
	if err := b.check(exp10, len(coeffText)); err != nil {
		return Decimal{}, err
	}
	coeff, err := bigint.Parse(coeffText)
	if err != nil {
		return Decimal{}, ErrInvalid
	}
	return Decimal{neg: neg, coeff: coeff, exp10: int32(exp10)}, nil
}

func (d Decimal) fits(b bounds) error {
	return b.check(int64(d.exp10), d.coeff.DecimalDigits())
}

func (d Decimal) ValidateOutputBounds() error {
	return d.fits(outputBounds)
}

func (d Decimal) intermediate() (Decimal, error) {
	if err := d.fits(intermediateBounds); err != nil {
		return Decimal{}, err
	}
	return d, nil
}

func intermediateResult(neg bool, coeff bigint.BigUint, exp10 int64) (Decimal, error) {
	if coeff.IsZero() {
		return Decimal{}, nil
	}
	coeff, zeros := coeff.StripTrailingDecimalZeros()
	exp10 += int64(zeros)
	if err := intermediateBounds.check(exp10, coeff.DecimalDigits()); err != nil {
		return Decimal{}, err
	}
	return Decimal{neg: neg, coeff: coeff, exp10: int32(exp10)}, nil
}

func (d Decimal) CheckedAdd(rhs Decimal) (Decimal, error) {
	return d.checkedSignedAdd(rhs, rhs.neg)
}

func (d Decimal) CheckedSub(rhs Decimal) (Decimal, error) {
	return d.checkedSignedAdd(rhs, !rhs.neg)
}

func (d Decimal) checkedSignedAdd(rhs Decimal, rhsNeg bool) (Decimal, error) {
	if rhs.IsZero() {
		return d.intermediate()
	}
	if d.IsZero() {
		rhs.neg = rhsNeg
		return rhs.intermediate()
	}
	// Reject large operands before allocating power-of-ten shifts.
	if d.fits(intermediateBounds) != nil || rhs.fits(intermediateBounds) != nil {
		return Decimal{}, ErrOutOfBounds
	}
	exp10 := min(d.exp10, rhs.exp10)
	left := d.coeff.MulPow10(uint32(d.exp10 - exp10))
	right := rhs.coeff.MulPow10(uint32(rhs.exp10 - exp10))
	if d.neg == rhsNeg {
		return intermediateResult(d.neg, left.Add(right), int64(exp10))
	}
	switch left.Cmp(right) {
	case 0:
		return Decimal{}, nil
	case -1:
		coeff, _ := right.Sub(left)
		return intermediateResult(rhsNeg, coeff, int64(exp10))
	default:
		coeff, _ := left.Sub(right)
		return intermediateResult(d.neg, coeff, int64(exp10))
	}
}

func (d Decimal) CheckedMul(rhs Decimal) (Decimal, error) {
	return d.CheckedMulScaled(rhs, 0)
}

// CheckedMulScaled combines the unit conversion with the product before testing bounds.
func (d Decimal) CheckedMulScaled(rhs Decimal, power int32) (Decimal, error) {
	if d.IsZero() || rhs.IsZero() {
		return Decimal{}, nil
	}
	if d.fits(intermediateBounds) != nil || rhs.fits(intermediateBounds) != nil {
		return Decimal{}, ErrOutOfBounds
	}
	exp10 := int64(d.exp10) + int64(rhs.exp10) + int64(power)
	if exp10 < math.MinInt32 || exp10 > math.MaxInt32 {
		return Decimal{}, ErrOutOfBounds
	}
	return intermediateResult(d.neg != rhs.neg, d.coeff.Mul(rhs.coeff), exp10)
}

func (d Decimal) CheckedMulPow10(power int32) (Decimal, error) {
	if d.IsZero() {
		return Decimal{}, nil
	}
	exp10 := int64(d.exp10) + int64(power)
	if err := intermediateBounds.check(exp10, d.coeff.DecimalDigits()); err != nil {
		return Decimal{}, err
	}
	d.exp10 = int32(exp10)
	return d, nil
}

// Cmp compares by numeric value, regardless of the storage representation.
func (d Decimal) Cmp(rhs Decimal) int {
	if d.neg != rhs.neg {
		if d.neg {
			return -1
		}
		return 1
	}
	order := d.magnitudeCmp(rhs)
	if d.neg {
		return -order
	}
	return order
}

func (d Decimal) magnitudeCmp(rhs Decimal) int {
	if d.exp10 == rhs.exp10 || d.IsZero() || rhs.IsZero() {
		return d.coeff.Cmp(rhs.coeff)
	}
	msb, rhsMSB := d.MSBExp10(), rhs.MSBExp10()
	if msb < rhsMSB {
		return -1
	}
	if msb > rhsMSB {
		return 1
	}
	// Equal highest exponents: the aligned strings differ only by implicit
	// trailing zeros, so a prefix match is decided by the longer coefficient.
	return strings.Compare(d.coeff.String(), rhs.coeff.String())
}

func fixedDigits(digits string, point int) string {
	switch {
	case point <= 0:
		return "0." + strings.Repeat("0", -point) + digits
	case point < len(digits):
		return digits[:point] + "." + digits[point:]
	default:
		return digits + strings.Repeat("0", point-len(digits))
	}
}

func (d Decimal) String() string {
	digits, exp := d.coeff.String(), d.MSBExp10()
	sign := ""
	if d.neg {
		sign = "-"
	}
	if exp >= -6 && exp < 21 {
		return sign + fixedDigits(digits, int(exp)+1)
	}
	if len(digits) > 1 {
		digits = digits[:1] + "." + digits[1:]
	}
	return sign + digits + "e" + strconv.FormatInt(int64(exp), 10)
}

func (d Decimal) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

func (d *Decimal) UnmarshalJSON(text []byte) error {
	parsed, err := parseJSON(string(text), outputBounds)
	if err == nil {
		*d = parsed
	}
	return err
}

// ToLegacyF64String is only for recognizing the exact bytes of a stored legacy
// CCS amount. New parsing, storage, and monetary math do not use float64.
func (d Decimal) ToLegacyF64String() (string, bool) {
	f, err := strconv.ParseFloat(d.String(), 64)
	if err != nil || math.IsInf(f, 0) {
		return "", false
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	if f == 0 {
		return fixed, true
	}
	magnitude := math.Abs(f)
	// Rust's shortest formatter prefers the higher magnitude at an exact
	// tie, unlike Go's ties-to-even. Check the one adjacent decimal only if
	// the Go result is exactly half a shortest digit below the binary value.
	shortest, err := ParseStored(strconv.FormatFloat(magnitude, 'e', -1, 64))
	if err != nil {
		return fixed, true
	}
	step := Decimal{coeff: bigint.FromUint64(1), exp10: shortest.exp10}
	delta := new(big.Rat).Sub(new(big.Rat).SetFloat64(magnitude), RatFromDecimal(shortest).value())
	if delta.Sign() <= 0 || delta.Add(delta, delta).Cmp(RatFromDecimal(step).value()) != 0 {
		return fixed, true
	}
	next, err := shortest.CheckedAdd(step)
	if err != nil {
		return fixed, true
	}
	roundTrip, err := strconv.ParseFloat(next.String(), 64)
	if err != nil || roundTrip != magnitude {
		return fixed, true
	}
	sign := ""
	if math.Signbit(f) {
		sign = "-"
	}
	return sign + fixedDigits(next.coeff.String(), int(next.MSBExp10())+1), true
}
