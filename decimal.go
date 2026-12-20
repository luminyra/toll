package toll

import (
	"log/slog"
	"math"
	"math/big"
	"math/bits"
	"strconv"
	"strings"

	"github.com/luminyra/errs"
)

// parseScaled parses a decimal string, optionally signed and with an
// exponent, and returns it multiplied by 10^scale as an integer. Digits
// below the scale are rounded half away from zero; exact reports whether
// none were dropped.
func parseScaled(s string, scale int) (v int64, exact bool, err error) {
	in := s
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	var digits []byte
	frac, seenDigit, seenDot := 0, false, false
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			seenDigit = true
			if len(digits) > 0 || c != '0' {
				digits = append(digits, c)
			}
			if seenDot {
				frac++
			}
		case c == '.' && !seenDot:
			seenDot = true
		default:
			goto exponent
		}
	}
exponent:
	if !seenDigit {
		return 0, false, errs.Wrap(ErrSyntax, "", slog.String("input", in))
	}
	exp := 0
	if i < len(s) {
		if s[i] != 'e' && s[i] != 'E' {
			return 0, false, errs.Wrap(ErrSyntax, "", slog.String("input", in))
		}
		e, perr := strconv.Atoi(s[i+1:])
		if perr != nil {
			return 0, false, errs.Wrap(ErrSyntax, "", slog.String("input", in))
		}
		if e > 1000 || e < -1000 {
			if e > 0 && len(digits) > 0 {
				return 0, false, errs.Wrap(ErrOverflow, "", slog.String("input", in))
			}
			return 0, len(digits) == 0, nil
		}
		exp = e
	}
	// value = digits × 10^(exp - frac + scale)
	shift := exp - frac + scale
	keep := len(digits) + shift
	var u uint64
	exact = true
	for j := range keep {
		d := uint64(0)
		if j < len(digits) {
			d = uint64(digits[j] - '0')
		}
		hi, lo := bits.Mul64(u, 10)
		lo, carry := bits.Add64(lo, d, 0)
		if hi != 0 || carry != 0 || lo > math.MaxInt64 {
			return 0, false, errs.Wrap(ErrOverflow, "", slog.String("input", in))
		}
		u = lo
	}
	start := max(keep, 0)
	for j := start; j < len(digits); j++ {
		if digits[j] != '0' {
			exact = false
			break
		}
	}
	if keep >= 0 && keep < len(digits) && digits[keep] >= '5' {
		if u == math.MaxInt64 {
			return 0, false, errs.Wrap(ErrOverflow, "", slog.String("input", in))
		}
		u++
	}
	v = int64(u)
	if neg {
		v = -v
	}
	return v, exact, nil
}

// parseExact parses s at the given scale and rejects digits below it.
func parseExact(s string, scale int) (int64, error) {
	v, exact, err := parseScaled(s, scale)
	if err != nil {
		return 0, err
	}
	if !exact {
		return 0, errs.Wrap(ErrPrecision, "", slog.String("input", s))
	}
	return v, nil
}

// formatScaled formats v / 10^scale with at least minFrac fractional digits.
func formatScaled(v int64, scale, minFrac int) string {
	u := uint64(v)
	neg := v < 0
	if neg {
		u = -u
	}
	pow := uint64(1)
	for range scale {
		pow *= 10
	}
	whole, frac := u/pow, u%pow
	var b []byte
	if neg {
		b = append(b, '-')
	}
	b = strconv.AppendUint(b, whole, 10)
	fs := strconv.FormatUint(frac, 10)
	fs = strings.Repeat("0", scale-len(fs)) + fs
	n := len(fs)
	for n > minFrac && fs[n-1] == '0' {
		n--
	}
	if n > 0 {
		b = append(b, '.')
		b = append(b, fs[:n]...)
	}
	return string(b)
}

// mulDivRound returns round(a × b × c / d) for a positive d, rounding
// halves away from zero, or ErrOverflow if it exceeds int64.
func mulDivRound(a, b, c, d int64) (int64, error) {
	neg := (a < 0) != (b < 0) != (c < 0)
	limit := uint64(math.MaxInt64)
	if neg {
		limit++ // -2^63 fits
	}
	if hi, lo := bits.Mul64(abs64(a), abs64(b)); hi == 0 {
		if hi2, n := bits.Mul64(lo, abs64(c)); hi2 == 0 {
			if n2, carry := bits.Add64(n, uint64(d/2), 0); carry == 0 {
				q := n2 / uint64(d)
				if q > limit {
					return 0, errs.Wrap(ErrOverflow, "")
				}
				if neg {
					return int64(-q), nil
				}
				return int64(q), nil
			}
		}
	}
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	n.Mul(n, big.NewInt(c))
	n.Abs(n)
	n.Add(n, big.NewInt(d/2))
	n.Quo(n, big.NewInt(d))
	if neg {
		n.Neg(n)
	}
	if !n.IsInt64() {
		return 0, errs.Wrap(ErrOverflow, "")
	}
	return n.Int64(), nil
}

// abs64 returns the magnitude of v, which fits a uint64 even for MinInt64.
func abs64(v int64) uint64 {
	if v < 0 {
		return -uint64(v)
	}
	return uint64(v)
}
