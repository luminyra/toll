package toll

import (
	"errors"
	"math"
	"testing"
)

func TestParseScaled(t *testing.T) {
	cases := []struct {
		in    string
		scale int
		want  int64
		exact bool
		err   error
	}{
		{"1", 9, 1_000_000_000, true, nil},
		{"-1.5", 9, -1_500_000_000, true, nil},
		{"+0.000000001", 9, 1, true, nil},
		{"0.0000000015", 9, 2, false, nil},
		{"0.0000000014", 9, 1, false, nil},
		{"0.00000000049", 9, 0, false, nil},
		{"0.0000000005", 9, 1, false, nil},
		{"3e-06", 12, 3_000_000, true, nil},
		{"3.75E-06", 12, 3_750_000, true, nil},
		{"1.5e-07", 12, 150_000, true, nil},
		{"1e+2", 0, 100, true, nil},
		{"1e2000", 0, 0, false, ErrOverflow},
		{"0e2000", 0, 0, true, nil},
		{"1e-2000", 0, 0, false, nil},
		{".5", 1, 5, true, nil},
		{"5.", 1, 50, true, nil},
		{"007", 0, 7, true, nil},
		{"0.000", 2, 0, true, nil},
		{"9223372036854775807", 0, math.MaxInt64, true, nil},
		{"9223372036854775808", 0, 0, false, ErrOverflow},
		{"9223372036854775807.5", 0, 0, false, ErrOverflow},
		{"92233720368547758070", 0, 0, false, ErrOverflow},
		{"", 0, 0, false, ErrSyntax},
		{"-", 0, 0, false, ErrSyntax},
		{".", 0, 0, false, ErrSyntax},
		{"1.2.3", 0, 0, false, ErrSyntax},
		{"1e", 0, 0, false, ErrSyntax},
		{"1x", 0, 0, false, ErrSyntax},
		{"e5", 0, 0, false, ErrSyntax},
	}
	for _, c := range cases {
		got, exact, err := parseScaled(c.in, c.scale)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("parseScaled(%q) err = %v, want %v", c.in, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want || exact != c.exact {
			t.Errorf("parseScaled(%q, %d) = %d, %v, %v; want %d, %v", c.in, c.scale, got, exact, err, c.want, c.exact)
		}
	}
}

func TestFormatScaled(t *testing.T) {
	cases := []struct {
		v           int64
		scale, minF int
		want        string
	}{
		{1_500_000_000, 9, 2, "1.50"},
		{75, 9, 2, "0.000000075"},
		{-500_000_000, 9, 2, "-0.50"},
		{0, 9, 2, "0.00"},
		{math.MinInt64, 9, 2, "-9223372036.854775808"},
		{3_000_000, 6, 0, "3"},
		{75_000, 6, 0, "0.075"},
	}
	for _, c := range cases {
		if got := formatScaled(c.v, c.scale, c.minF); got != c.want {
			t.Errorf("formatScaled(%d) = %q, want %q", c.v, got, c.want)
		}
	}
}

func TestMulDivRound(t *testing.T) {
	cases := []struct {
		a, b, c, d, want int64
		err              bool
	}{
		{3, 5, 1, 2, 8, false},
		{1, 1, 1, 3, 0, false},
		{1_000_000_000_000, 15_000_000, 1_000_000, 1_000_000_000, 15_000_000_000_000_000, false},
		{math.MaxInt64, math.MaxInt64, 1, math.MaxInt64, math.MaxInt64, false},
		{math.MaxInt64, 2, 1, 1, 0, true},
		{math.MaxInt64, 1, 1, 1, math.MaxInt64, false},
		{math.MaxInt64 / 2, 2, 1, 1, math.MaxInt64 - 1, false},
		// Negative operands round halves away from zero, like positive ones.
		{-3, 5, 1, 2, -8, false},
		{3, -5, 1, 2, -8, false},
		{-3, -5, 1, 2, 8, false},
		{-1, 1, 1, 3, 0, false},
		{-2, 1, 1, 3, -1, false},
		{math.MinInt64, 1, 1, 1, math.MinInt64, false},
		{math.MinInt64, -1, 1, 1, 0, true},
		{math.MinInt64, 2, 1, 1, 0, true},
		{math.MinInt64, 3, 1, 3, math.MinInt64, false},
	}
	for _, c := range cases {
		got, err := mulDivRound(c.a, c.b, c.c, c.d)
		if (err != nil) != c.err || !c.err && got != c.want {
			t.Errorf("mulDivRound(%d,%d,%d,%d) = %d, %v; want %d", c.a, c.b, c.c, c.d, got, err, c.want)
		}
	}
	// The fast path's rounding addition overflowing falls back to big.
	if got, err := mulDivRound(math.MaxInt64, 2, 1, 4); err != nil || got != math.MaxInt64/2+1 {
		t.Errorf("rounding carry = %d, %v", got, err)
	}
}
