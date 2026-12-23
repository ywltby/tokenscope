// Package format provides the application display formats independently of
// UI widgets, leaving the calculated values unchanged.
package format

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// MoneyScenario selects the presentation appropriate for a USD value.
type MoneyScenario string

const (
	Request       MoneyScenario = "request"
	Summary       MoneyScenario = "summary"
	Unit          MoneyScenario = "unit"
	Exact         MoneyScenario = "exact"
	Popover       MoneyScenario = "popover"
	FormulaResult MoneyScenario = "formula-result"
)

type decimalView struct {
	sign, digits string
	order        int // Power of ten of the first significant digit.
}

var decimalText = regexp.MustCompile("^([+-]?)(?:([0-9]+)(?:\\.([0-9]*))?|\\.([0-9]+))(?:[eE]([+-]?[0-9]+))?$")

// trimDisplaySpace matches the whitespace accepted by the old JS formatters,
// including the BOM and excluding NEL.
func trimDisplaySpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', '\u2028', '\u2029', '\ufeff':
			return true
		}
		return unicode.Is(unicode.Zs, r)
	})
}

func isEnglish(locale string) bool { return locale == "en" || locale == "en-US" }

func parseMoney(raw string) (decimalView, bool) {
	raw = trimDisplaySpace(raw)
	// Preserve the original limits on decimal text and rendered padding.
	if len(raw) > 4096 {
		return decimalView{}, false
	}
	m := decimalText.FindStringSubmatch(raw)
	if m == nil {
		return decimalView{}, false
	}
	fraction := m[3] + m[4] // At most one captured fractional form is present.
	digits := strings.TrimLeft(m[2]+fraction, "0")
	if digits == "" {
		return decimalView{digits: "0"}, true
	}
	exp := 0
	if m[5] != "" {
		var err error
		exp, err = strconv.Atoi(m[5])
		// An exponent outside this range cannot be compensated by the
		// coefficient and may overflow addition otherwise.
		if err != nil || exp < -1000-len(raw) || exp > 1000+len(raw) {
			return decimalView{}, false
		}
	}
	order := exp + len(digits) - len(fraction) - 1
	if order < -1000 || order > 1000 {
		return decimalView{}, false
	}
	sign := ""
	if m[1] == "-" {
		sign = "-"
	}
	return decimalView{sign: sign, digits: strings.TrimRight(digits, "0"), order: order}, true
}

// roundDigits keeps the first keep digits, rounding half up on the first
// discarded digit. A carry can add one result digit.
func roundDigits(digits string, keep int) string {
	switch {
	case keep < 0:
		return "0"
	case keep == 0:
		if digits[0] >= '5' {
			return "1"
		}
		return "0"
	case keep >= len(digits):
		return digits + strings.Repeat("0", keep-len(digits))
	case digits[keep] < '5':
		return digits[:keep]
	}
	p := keep - 1
	for p >= 0 && digits[p] == '9' {
		p--
	}
	if p < 0 {
		return "1" + strings.Repeat("0", keep)
	}
	return digits[:p] + string(digits[p]+1) + strings.Repeat("0", keep-p-1)
}

func fixedDecimal(digits string, places int) string {
	if places == 0 {
		return digits
	}
	if len(digits) <= places {
		digits = strings.Repeat("0", places+1-len(digits)) + digits
	}
	point := len(digits) - places
	return digits[:point] + "." + digits[point:]
}

func decimalScientific(digits string, order int) string {
	mantissa := digits[:1]
	if len(digits) > 1 {
		mantissa += "." + digits[1:]
	}
	if order >= 0 {
		mantissa += "e+"
	} else {
		mantissa += "e"
	}
	return mantissa + strconv.Itoa(order)
}

func exactMoney(d decimalView) string {
	if d.order < -6 || d.order >= 21 {
		return decimalScientific(d.digits, d.order)
	}
	point := d.order + 1
	if point <= 0 {
		return "0." + strings.Repeat("0", -point) + d.digits
	}
	if point >= len(d.digits) {
		return d.digits + strings.Repeat("0", point-len(d.digits))
	}
	return d.digits[:point] + "." + d.digits[point:]
}

func compactMoney(d decimalView) string {
	places := 2
	if d.order < -3 {
		places = 6
	} else if d.order < 0 {
		places = 4
	}
	rounded := roundDigits(d.digits, d.order+places+1)
	if rounded == "0" {
		// Preserve nonzero values too small for the usual fixed point format.
		rounded = roundDigits(d.digits, 3)
		if len(rounded) > 3 {
			d.order++
		}
		return decimalScientific(rounded[:3], d.order)
	}
	return fixedDecimal(rounded, places)
}

// popoverMoney rounds the backend amount once. Formula results include
// the comparison sign so a rounded subtotal is never an exact equality.
func popoverMoney(d decimalView, formula bool) string {
	const places = 4
	keep := d.order + places + 1
	digits := roundDigits(d.digits, keep)
	if digits == "0" && d.digits != "0" {
		if d.sign == "-" {
			return ">-$0.0001"
		}
		return "<$0.0001"
	}
	amount := d.sign + "$" + groupDecimal(fixedDecimal(digits, places))
	if !formula {
		return amount
	}
	if keep < len(d.digits) {
		return "≈ " + amount
	}
	return "= " + amount
}

// Money formats a decimal USD string. Summary and Request use compact
// rounding, Popover and FormulaResult use four places, and Exact and Unit
// preserve all significant digits. Empty or invalid text is unknown.
func Money(raw string, scenario MoneyScenario, locale ...string) string {
	v, ok := parseMoney(raw)
	if !ok {
		if len(locale) != 0 && isEnglish(locale[0]) {
			return "Unknown"
		}
		return "未知"
	}
	if scenario == Popover || scenario == FormulaResult {
		return popoverMoney(v, scenario == FormulaResult)
	}
	if v.digits == "0" {
		return "$0.00"
	}
	if scenario == Exact || scenario == Unit {
		return v.sign + "$" + groupDecimal(exactMoney(v))
	}
	return v.sign + "$" + groupDecimal(compactMoney(v))
}
