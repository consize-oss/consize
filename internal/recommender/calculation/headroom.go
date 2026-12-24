// Package calculation contains the deterministic, integer-bounded headroom formula.
package calculation

import (
	"errors"
	"math"
	"math/big"
	"strconv"
)

type Config struct {
	HeadroomRatio, MaxReductionRatio float64
	MinimumRequest, Rounding         int64
}

func rational(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'f', -1, 64))
	return r
}
func ceil(r *big.Rat) *big.Int {
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}
func Calculate(current int64, observed float64, scale int64, c Config) (int64, []string, error) {
	if math.IsNaN(c.HeadroomRatio) || math.IsInf(c.HeadroomRatio, 0) || c.HeadroomRatio < 1 || c.HeadroomRatio > 100 || math.IsNaN(c.MaxReductionRatio) || math.IsInf(c.MaxReductionRatio, 0) || c.MaxReductionRatio <= 0 || c.MaxReductionRatio > .25 || c.MinimumRequest <= 0 || c.Rounding <= 0 {
		return 0, nil, errors.New("invalid headroom configuration")
	}
	if current <= 0 || observed <= 0 || math.IsNaN(observed) || math.IsInf(observed, 0) || scale <= 0 {
		return 0, nil, errors.New("usage must be positive and finite")
	}
	amount := new(big.Rat).Mul(rational(observed), rational(c.HeadroomRatio))
	amount.Mul(amount, new(big.Rat).SetInt64(scale))
	proposed := ceil(amount)
	capValue := ceil(new(big.Rat).Mul(new(big.Rat).SetInt64(current), new(big.Rat).Sub(big.NewRat(1, 1), rational(c.MaxReductionRatio))))
	applied := []string{"headroom"}
	for _, bound := range []struct {
		n    *big.Int
		name string
	}{{capValue, "maximum_reduction"}, {big.NewInt(c.MinimumRequest), "minimum_request"}} {
		if proposed.Cmp(bound.n) < 0 {
			proposed.Set(bound.n)
			applied = append(applied, bound.name)
		}
	}
	if c.Rounding <= 0 {
		return 0, nil, errors.New("rounding must be positive")
	}
	step := big.NewInt(c.Rounding)
	q, rem := new(big.Int).QuoRem(proposed, step, new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
		applied = append(applied, "round_up")
	}
	proposed.Mul(q, step)
	if !proposed.IsInt64() {
		return 0, nil, errors.New("request quantity overflow")
	}
	return proposed.Int64(), applied, nil
}
