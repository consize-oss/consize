package calculation

import (
	"math"
	"math/big"
	"testing"
)

func FuzzIntegerHeadroomSafety(f *testing.F) {
	f.Add(int64(1000), .4)
	f.Add(int64(math.MaxInt64), 1.0)
	f.Fuzz(func(t *testing.T, current int64, usage float64) {
		cfg := Config{HeadroomRatio: 1.5, MaxReductionRatio: .25, MinimumRequest: 10, Rounding: 1}
		v, _, err := Calculate(current, usage, 1000, cfg)
		if err != nil {
			return
		}
		if v <= 0 {
			t.Fatal("non-positive request")
		}
		if v < current && new(big.Rat).SetFrac(big.NewInt(current-v), big.NewInt(current)).Cmp(big.NewRat(1, 4)) > 0 {
			t.Fatal("exceeded maximum reduction")
		}
	})
}
