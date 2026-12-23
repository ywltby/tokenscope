package format

import (
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

type tokenStep struct {
	exp, axisPlaces int
	unit            string
}

type tokenScale struct {
	steps         []tokenStep
	scientificExp int
}

var (
	chineseTokenScale = tokenScale{[]tokenStep{{4, 0, "万"}, {8, 1, "亿"}, {12, 1, "万亿"}}, 16}
	englishTokenScale = tokenScale{[]tokenStep{{3, 1, "K"}, {6, 1, "M"}, {9, 1, "B"}, {12, 1, "T"}}, 15}
)

func tokenScaleFor(locale string) tokenScale {
	if isEnglish(locale) {
		return englishTokenScale
	}
	return chineseTokenScale
}

func (s tokenScale) nextExp(i int) int {
	if i+1 == len(s.steps) {
		return s.scientificExp
	}
	return s.steps[i+1].exp
}

func superscript(text string) string {
	digits := [...]string{"⁰", "¹", "²", "³", "⁴", "⁵", "⁶", "⁷", "⁸", "⁹"}
	var b strings.Builder
	for _, ch := range text {
		if ch == '-' {
			b.WriteString("⁻")
		} else {
			b.WriteString(digits[ch-'0'])
		}
	}
	return b.String()
}

func tokensScientific(digits string) string {
	exponent := len(digits) - 1
	mantissa := roundDigits(digits, 3)
	if len(mantissa) > 3 {
		exponent++
		mantissa = mantissa[:3]
	}
	return fixedDecimal(mantissa, 2) + " × 10" + superscript(strconv.Itoa(exponent))
}

// GroupDecimalInteger inserts thousands separators without parsing the
// integer, so even totals beyond machine precision retain every digit.
func GroupDecimalInteger(raw string) string {
	digits := strings.TrimPrefix(raw, "-")
	if len(digits) <= 3 {
		return raw
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return raw
		}
	}
	var out strings.Builder
	out.Grow(len(raw) + (len(digits)-1)/3)
	out.WriteString(raw[:len(raw)-len(digits)])
	first := (len(digits)-1)%3 + 1
	out.WriteString(digits[:first])
	for i := first; i < len(digits); i += 3 {
		out.WriteByte(',')
		out.WriteString(digits[i : i+3])
	}
	return out.String()
}

// Count formats a displayed count, keeping machine-readable keys separate.
func Count(n uint64) string {
	return GroupDecimalInteger(strconv.FormatUint(n, 10))
}

// TokenCount preserves exact totals even beyond the uint64 range.
func TokenCount(n bigint.BigUint) string {
	return GroupDecimalInteger(n.String())
}

// groupDecimal runs after rounding and leaves the fractional digits intact.
func groupDecimal(text string) string {
	whole, _, _ := strings.Cut(text, ".")
	if len(whole) <= 3 {
		return text
	}
	return GroupDecimalInteger(whole) + text[len(whole):]
}

// LegendTokens keeps the exact count when a compact unit is not applicable.
func LegendTokens(raw, locale string) string {
	if value := SummaryTokenUnit(raw, locale); value != "tokens" {
		return value
	}
	return GroupDecimalInteger(raw) + " tokens"
}

// SummaryTokenUnit gives the approximate unit line below the exact token
// total. The operand stays decimal text, even beyond a machine integer or
// floating point range.
func SummaryTokenUnit(raw, locale string) string {
	raw = trimDisplaySpace(raw)
	digits := strings.TrimPrefix(raw, "-")
	sign := ""
	if len(digits) != len(raw) {
		sign = "-"
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return "tokens"
		}
	}
	digits = strings.TrimLeft(digits, "0")
	order := len(digits) - 1
	scale := tokenScaleFor(locale)
	if order < scale.steps[0].exp {
		return "tokens"
	}
	const places = 2
	for i, step := range scale.steps {
		next := scale.nextExp(i)
		if order >= next {
			continue
		}
		rounded := roundDigits(digits, len(digits)-step.exp+places)
		if len(rounded) > next-step.exp+places {
			continue // Rounding crossed into the next unit.
		}
		unitSpace := " "
		if isEnglish(locale) {
			unitSpace = ""
		}
		return "≈ " + sign + groupDecimal(fixedDecimal(rounded, places)) + unitSpace + step.unit + " tokens"
	}
	return "≈ " + sign + tokensScientific(digits) + " tokens"
}

// chartRound returns the integer coefficient rounded from the actual
// floating-point coordinate. Rat.FloatString breaks ties away from zero just
// as the old chart did with toFixed and toExponential. Token totals and
// money never go through this lossy chart-coordinate path.
func chartRound(value float64, places int) string {
	r := new(big.Rat).SetFloat64(value)
	if places < 0 {
		divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-places)), nil)
		r.Quo(r, new(big.Rat).SetInt(divisor))
		places = 0
	}
	return strings.TrimLeft(strings.ReplaceAll(r.FloatString(places), ".", ""), "0")
}

func chartParts(value float64, places int) (mantissa string, exponent int) {
	_, exp, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
	exponent, _ = strconv.Atoi(exp)
	digits := chartRound(value, places-exponent)
	if len(digits) > places+1 {
		exponent++
		digits = digits[:places+1]
	}
	return fixedDecimal(digits, places), exponent
}

func trimFraction(s string) string {
	if strings.Contains(s, ".") {
		return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s
}

func chartScientific(value float64, scalePow10 int) string {
	mantissa, exponent := chartParts(value, 1)
	exp := new(big.Int).Add(big.NewInt(int64(exponent)), big.NewInt(int64(scalePow10)))
	return trimFraction(mantissa) + " × 10" + superscript(exp.String())
}

// CompactTokenAxis formats a chart coordinate. scalePow10 reverses the chart's
// drawing scale only for labels and can exceed the range of a float power.
func CompactTokenAxis(value float64, scalePow10 int, locale string) string {
	switch {
	case value == 0:
		return "0"
	case math.IsNaN(value):
		return "NaN"
	case math.IsInf(value, 1):
		return "Infinity"
	case math.IsInf(value, -1):
		return "-Infinity"
	}
	sign := ""
	if value < 0 {
		sign = "-"
		value = -value
	}
	scale := tokenScaleFor(locale)
	if scalePow10 > 0 {
		mantissa, exp := chartParts(value, 11)
		if scalePow10 >= scale.scientificExp-exp {
			return sign + chartScientific(value, scalePow10)
		}
		value, _ = strconv.ParseFloat(mantissa+"e"+strconv.Itoa(exp+scalePow10), 64)
	}
	if value < math.Pow10(scale.steps[0].exp) {
		if value < 1e-6 {
			mantissa, exp, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
			power, _ := strconv.Atoi(exp)
			return sign + decimalScientific(strings.ReplaceAll(mantissa, ".", ""), power)
		}
		return sign + groupDecimal(strconv.FormatFloat(value, 'f', -1, 64))
	}
	for i, step := range scale.steps {
		next := scale.nextExp(i)
		if value >= math.Pow10(next) {
			continue
		}
		rounded := chartRound(value/math.Pow10(step.exp), step.axisPlaces)
		if len(rounded) > next-step.exp+step.axisPlaces {
			continue // Rounding crossed into the next unit.
		}
		return sign + groupDecimal(trimFraction(fixedDecimal(rounded, step.axisPlaces))) + step.unit
	}
	return sign + chartScientific(value, 0)
}
