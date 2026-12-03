package decimal

import (
	"errors"
	"math/big"
)

var ErrDivideByZero = errors.New("有理数除数为零")

// BigRat is an immutable exact rational. Its zero value represents zero.
type BigRat struct {
	rat *big.Rat
}

var zeroRat big.Rat

func (r BigRat) value() *big.Rat {
	if r.rat == nil {
		return &zeroRat
	}
	return r.rat
}

func newRat(r *big.Rat) BigRat {
	if r.Sign() == 0 {
		return BigRat{}
	}
	return BigRat{r}
}

func RatFromDecimal(d Decimal) BigRat {
	if d.IsZero() {
		return BigRat{}
	}
	if d.exp10 >= 0 {
		num := d.coeff.MulPow10(uint32(d.exp10)).BigInt()
		if d.neg {
			num.Neg(num)
		}
		return BigRat{new(big.Rat).SetInt(num)}
	}
	num := d.coeff.BigInt()
	if d.neg {
		num.Neg(num)
	}
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(-int64(d.exp10)), nil)
	return BigRat{new(big.Rat).SetFrac(num, den)}
}

// RatFromScaledInteger expresses d in units of the shared 10^commonExp scale.
func RatFromScaledInteger(d Decimal, commonExp int32) (BigRat, error) {
	if d.IsZero() {
		return BigRat{}, nil
	}
	shift := int64(d.exp10) - int64(commonExp)
	if shift < 0 || shift > int64(intermediateBounds.msb-intermediateBounds.lsb) {
		return BigRat{}, ErrOutOfBounds
	}
	num := d.coeff.MulPow10(uint32(shift)).BigInt()
	if d.neg {
		num.Neg(num)
	}
	return BigRat{new(big.Rat).SetInt(num)}, nil
}

func (r BigRat) IsZero() bool     { return r.value().Sign() == 0 }
func (r BigRat) IsNegative() bool { return r.value().Sign() < 0 }
func (r BigRat) Cmp(rhs BigRat) int {
	return r.value().Cmp(rhs.value())
}
func (r BigRat) Add(rhs BigRat) BigRat {
	return newRat(new(big.Rat).Add(r.value(), rhs.value()))
}
func (r BigRat) Sub(rhs BigRat) BigRat {
	return newRat(new(big.Rat).Sub(r.value(), rhs.value()))
}
func (r BigRat) Mul(rhs BigRat) BigRat {
	return newRat(new(big.Rat).Mul(r.value(), rhs.value()))
}
func (r BigRat) Div(rhs BigRat) (BigRat, error) {
	if rhs.IsZero() {
		return BigRat{}, ErrDivideByZero
	}
	return newRat(new(big.Rat).Quo(r.value(), rhs.value())), nil
}
