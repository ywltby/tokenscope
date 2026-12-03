// Package bigint implements immutable, exact nonnegative counters.
package bigint

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"math/bits"
	"strconv"
	"strings"
	"unsafe"
)

const MaxSafeJSInt uint64 = (1 << 53) - 1

var errInvalid = errors.New("非法的非负整数")

// BigUint stores all uint64 values inline. Large values use immutable big.Int
// storage and always exceed uint64; copying a BigUint cannot mutate another.
type BigUint struct {
	small uint64
	large *big.Int
}

func FromUint64(n uint64) BigUint { return BigUint{small: n} }

func Parse(text string) (BigUint, error) {
	if !digits(text) {
		return BigUint{}, errInvalid
	}
	text = strings.TrimLeft(text, "0")
	if text == "" {
		return BigUint{}, nil
	}
	if n, err := strconv.ParseUint(text, 10, 64); err == nil {
		return FromUint64(n), nil
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return BigUint{}, errInvalid
	}
	return owned(n), nil
}

func digits(text string) bool {
	if text == "" {
		return false
	}
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

func owned(n *big.Int) BigUint {
	if n.IsUint64() {
		return FromUint64(n.Uint64())
	}
	return BigUint{large: n}
}

func (n BigUint) readBig() *big.Int {
	if n.large != nil {
		return n.large
	}
	return new(big.Int).SetUint64(n.small)
}

// BigInt returns a mutable copy, never an alias of the stored number.
func (n BigUint) BigInt() *big.Int {
	if n.large == nil {
		return new(big.Int).SetUint64(n.small)
	}
	return new(big.Int).Set(n.large)
}

func (n BigUint) Uint64() (uint64, bool) { return n.small, n.large == nil }
func (n BigUint) IsZero() bool           { return n.large == nil && n.small == 0 }

// HeapBytes counts the additional allocation, including the big.Int header
// and the capacity of its word backing store.
func (n BigUint) HeapBytes() int {
	if n.large == nil {
		return 0
	}
	return int(unsafe.Sizeof(big.Int{})) + cap(n.large.Bits())*int(unsafe.Sizeof(big.Word(0)))
}

func (n BigUint) Cmp(other BigUint) int {
	if n.large != nil {
		if other.large == nil {
			return 1
		}
		return n.large.Cmp(other.large)
	}
	if other.large != nil || n.small < other.small {
		return -1
	}
	if n.small > other.small {
		return 1
	}
	return 0
}

func (n BigUint) Add(other BigUint) BigUint {
	if n.large == nil && other.large == nil {
		if sum, carry := bits.Add64(n.small, other.small, 0); carry == 0 {
			return FromUint64(sum)
		}
	}
	return owned(new(big.Int).Add(n.readBig(), other.readBig()))
}

func (n BigUint) Sub(other BigUint) (BigUint, bool) {
	if n.Cmp(other) < 0 {
		return BigUint{}, false
	}
	if n.large == nil {
		return FromUint64(n.small - other.small), true
	}
	return owned(new(big.Int).Sub(n.large, other.readBig())), true
}

func (n BigUint) Mul(other BigUint) BigUint {
	if n.large == nil && other.large == nil {
		if hi, lo := bits.Mul64(n.small, other.small); hi == 0 {
			return FromUint64(lo)
		}
	}
	return owned(new(big.Int).Mul(n.readBig(), other.readBig()))
}

// MulPow10 shifts by decimal places. Callers handling external input must
// bound power before requesting the allocation.
func (n BigUint) MulPow10(power uint32) BigUint {
	if power == 0 || n.IsZero() {
		return n
	}
	if power <= 19 {
		factor := uint64(1)
		for range power {
			factor *= 10
		}
		return n.Mul(FromUint64(factor))
	}
	exponent := new(big.Int).SetUint64(uint64(power))
	factor := new(big.Int).Exp(big.NewInt(10), exponent, nil)
	return owned(new(big.Int).Mul(n.readBig(), factor))
}

func (n BigUint) QuoRem(other BigUint) (BigUint, BigUint, bool) {
	if other.IsZero() {
		return BigUint{}, BigUint{}, false
	}
	if n.Cmp(other) < 0 {
		return BigUint{}, n, true
	}
	if n.large == nil {
		return FromUint64(n.small / other.small), FromUint64(n.small % other.small), true
	}
	q, r := new(big.Int).QuoRem(n.large, other.readBig(), new(big.Int))
	return owned(q), owned(r), true
}

func (n BigUint) DecimalDigits() int {
	if n.large != nil {
		return len(n.large.Text(10))
	}
	count := 1
	for remaining := n.small; remaining >= 10; remaining /= 10 {
		count++
	}
	return count
}

func (n BigUint) StripTrailingDecimalZeros() (BigUint, int) {
	if n.IsZero() {
		return n, 0
	}
	if n.large == nil {
		count, remainder := 0, n.small
		for remainder%10 == 0 {
			remainder /= 10
			count++
		}
		return FromUint64(remainder), count
	}
	text := n.String()
	stripped := strings.TrimRight(text, "0")
	if len(stripped) == len(text) {
		return n, 0
	}
	n, _ = Parse(stripped) // Produced by big.Int.Text, so the digits are valid.
	return n, len(text) - len(stripped)
}

func (n BigUint) String() string {
	if n.large != nil {
		return n.large.Text(10)
	}
	return strconv.FormatUint(n.small, 10)
}

func (n BigUint) MarshalJSON() ([]byte, error) {
	if n.large == nil && n.small <= MaxSafeJSInt {
		return strconv.AppendUint(nil, n.small, 10), nil
	}
	return strconv.AppendQuote(nil, n.String()), nil
}

func (n *BigUint) UnmarshalJSON(data []byte) error {
	text := string(bytes.Trim(data, " \t\r\n"))
	var v BigUint
	var err error
	switch {
	case strings.HasPrefix(text, "\""):
		var decoded string
		if err = json.Unmarshal([]byte(text), &decoded); err != nil {
			return err
		}
		v, err = Parse(decoded)
	case digits(text) && (len(text) == 1 || text[0] != '0'):
		var small uint64
		small, err = strconv.ParseUint(text, 10, 64)
		v = FromUint64(small)
	default:
		err = errInvalid
	}
	if err != nil {
		return err
	}
	*n = v
	return nil
}
