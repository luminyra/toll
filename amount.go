package toll

import (
	"math"

	"github.com/luminyra/errs"
)

// Amount is a sum of money in nano-dollars, billionths of a US dollar. An
// int64 holds about ±9.2 billion dollars, and a nano-dollar is small enough
// that pricing a single token rounds by at most half of one.
type Amount int64

// Common amounts.
const (
	Nano   Amount = 1
	Micro  Amount = 1_000
	Milli  Amount = 1_000_000
	Cent   Amount = 10_000_000
	Dollar Amount = 1_000_000_000
)

// ParseAmount parses a decimal number of dollars, such as "12.5", "-0.03"
// or "0.000000001". It rejects digits below a nano-dollar with
// [ErrPrecision].
func ParseAmount(s string) (Amount, error) {
	v, err := parseExact(s, 9)
	return Amount(v), errs.Wrap(err, "toll: parse amount")
}

// String formats the amount in dollars with at least two and at most nine
// decimal places, such as "1.50" or "0.000075".
func (a Amount) String() string { return formatScaled(int64(a), 9, 2) }

// MarshalText formats the amount like [Amount.String].
func (a Amount) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

// UnmarshalText parses the amount like [ParseAmount].
func (a *Amount) UnmarshalText(text []byte) error {
	v, err := ParseAmount(string(text))
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// Rate is a unit price in micro-dollars per million units, which is the
// form providers publish token prices in: Rate(3_000_000), or
// 3*[DollarPerMillion], is $3 per million tokens. The smallest rate is a
// millionth of a dollar per million units; the largest per-unit price is
// about $9.2 million.
type Rate int64

// DollarPerMillion is the rate of one dollar per million units.
const DollarPerMillion Rate = 1_000_000

// PerUnit returns the rate of a per-unit price, such as 4*Cent per image.
// A price beyond about $9.2 million a unit does not fit and returns the
// largest rate (the smallest for a negative price).
func PerUnit(price Amount) Rate {
	v, err := mulDivRound(int64(price), 1000, 1, 1)
	if err != nil {
		return saturate(price)
	}
	return Rate(v)
}

// saturate returns the largest rate of the sign of price.
func saturate(price Amount) Rate {
	if price < 0 {
		return Rate(math.MinInt64)
	}
	return Rate(math.MaxInt64)
}

// PerMinute returns the per-second rate of a per-minute price, such as
// 6*Milli a minute of transcribed audio, for a meter counted in seconds
// like [AudioSeconds]. The rate is rounded half up to a millionth of a
// dollar per million seconds, halves away from zero; a price above about
// $553 million a minute does not fit and returns the largest rate (the
// smallest for a negative price).
func PerMinute(price Amount) Rate {
	v, err := mulDivRound(int64(price), 1000, 1, 60)
	if err != nil {
		return saturate(price)
	}
	return Rate(v)
}

// ParseRate parses a decimal number of dollars per million units, such as
// "3" or "0.075".
func ParseRate(s string) (Rate, error) {
	v, err := parseExact(s, 6)
	return Rate(v), errs.Wrap(err, "toll: parse rate")
}

// String formats the rate in dollars per million units, such as "0.075".
func (r Rate) String() string { return formatScaled(int64(r), 6, 0) }

// MarshalText formats the rate like [Rate.String].
func (r Rate) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

// UnmarshalText parses the rate like [ParseRate].
func (r *Rate) UnmarshalText(text []byte) error {
	v, err := ParseRate(string(text))
	if err != nil {
		return err
	}
	*r = v
	return nil
}

// Factor scales prices, in millionths: [One] leaves them unchanged and
// 500_000 halves them. The zero Factor means "unset" wherever a field
// defaults to One.
type Factor int64

// One is the factor that leaves a price unchanged.
const One Factor = 1_000_000

// ParseFactor parses a decimal factor, such as "0.5" or "1.25".
func ParseFactor(s string) (Factor, error) {
	v, err := parseExact(s, 6)
	return Factor(v), errs.Wrap(err, "toll: parse factor")
}

// String formats the factor as a decimal, such as "1.25".
func (f Factor) String() string { return formatScaled(int64(f), 6, 0) }

// MarshalText formats the factor like [Factor.String].
func (f Factor) MarshalText() ([]byte, error) { return []byte(f.String()), nil }

// UnmarshalText parses the factor like [ParseFactor].
func (f *Factor) UnmarshalText(text []byte) error {
	v, err := ParseFactor(string(text))
	if err != nil {
		return err
	}
	*f = v
	return nil
}

// orOne returns f, or One when f is zero.
func (f Factor) orOne() Factor {
	if f == 0 {
		return One
	}
	return f
}

// mul multiplies two factors, rounding to a millionth.
func (f Factor) mul(g Factor) (Factor, error) {
	v, err := mulDivRound(int64(f), int64(g), 1, int64(One))
	return Factor(v), err
}
