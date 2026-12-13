package stats

import (
	"math"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-3 }

func TestSummarize(t *testing.T) {
	// mean 3, sample sd sqrt(2.5) = 1.5811, t(4) = 2.776, ci = 2.776*1.5811/sqrt(5) = 1.9630
	s := Summarize([]float64{1, 2, 3, 4, 5})
	if s.N != 5 || !near(s.Mean, 3) || !near(s.SD, 1.5811) || !near(s.CI95, 1.9630) {
		t.Errorf("summary = %+v", s)
	}
	c := Summarize([]float64{7, 7, 7})
	if c.Mean != 7 || c.SD != 0 || c.CI95 != 0 {
		t.Errorf("constant = %+v", c)
	}
	one := Summarize([]float64{4})
	if one.Mean != 4 || !math.IsNaN(one.SD) || !math.IsNaN(one.CI95) {
		t.Errorf("single = %+v", one)
	}
	if e := Summarize(nil); !math.IsNaN(e.Mean) || e.N != 0 {
		t.Errorf("empty = %+v", e)
	}
	// two values: t(1) = 12.706, sd = 1.4142, ci = 12.706*1.4142/1.4142
	if two := Summarize([]float64{1, 3}); !near(two.CI95, 12.706) {
		t.Errorf("two = %+v", two)
	}
}

func TestT975(t *testing.T) {
	for df, want := range map[int]float64{1: 12.706, 4: 2.776, 9: 2.262, 30: 2.042, 31: 1.960, 1000: 1.960} {
		if got := T975(df); got != want {
			t.Errorf("T975(%d) = %v, want %v", df, got, want)
		}
	}
	if !math.IsNaN(T975(0)) {
		t.Error("T975(0) must be NaN")
	}
}
