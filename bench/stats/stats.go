// Package stats computes the mean and the 95 percent confidence interval of
// repeated benchmark runs (Student t, two-sided).
package stats

import "math"

// t975 holds the 0.975 quantile of Student's t for 1..30 degrees of freedom.
var t975 = []float64{
	12.706, 4.303, 3.182, 2.776, 2.571, 2.447, 2.365, 2.306, 2.262, 2.228,
	2.201, 2.179, 2.160, 2.145, 2.131, 2.120, 2.110, 2.101, 2.093, 2.086,
	2.080, 2.074, 2.069, 2.064, 2.060, 2.056, 2.052, 2.048, 2.045, 2.042,
}

// T975 returns the two-sided 95 percent t quantile for df degrees of freedom.
// Above 30 it returns the normal value 1.960.
func T975(df int) float64 {
	if df < 1 {
		return math.NaN()
	}
	if df <= len(t975) {
		return t975[df-1]
	}
	return 1.960
}

// Summary is the mean of a sample with the half width of its 95 percent
// confidence interval: the interval is Mean-CI95 .. Mean+CI95.
type Summary struct {
	N    int
	Mean float64
	SD   float64 // sample standard deviation (n-1)
	CI95 float64
}

// Summarize returns the summary of xs. With fewer than 2 values SD and CI95 are NaN.
func Summarize(xs []float64) Summary {
	s := Summary{N: len(xs), SD: math.NaN(), CI95: math.NaN()}
	if s.N == 0 {
		s.Mean = math.NaN()
		return s
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	s.Mean = sum / float64(s.N)
	if s.N < 2 {
		return s
	}
	var ss float64
	for _, x := range xs {
		d := x - s.Mean
		ss += d * d
	}
	s.SD = math.Sqrt(ss / float64(s.N-1))
	s.CI95 = T975(s.N-1) * s.SD / math.Sqrt(float64(s.N))
	return s
}
