package balance

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

// outcome is what a simulated backend does with one request.
type outcome struct {
	mean time.Duration // of an exponential distribution, or fixed under 1 ms
	bad  bool
}

type result struct {
	errors   float64 // share of bad answers
	p99      time.Duration
	lateToC  float64 // share of the requests after 45 s that went to backend c
	requests int
}

// simulate sends 1,000 requests per second for 60 s to 4 backends through the
// real pool, in virtual time. The arrivals do not wait for answers.
func simulate(t *testing.T, strategy string, behave func(host string, at time.Duration) outcome) (r result) {
	synctest.Test(t, func(t *testing.T) {
		rnd := rand.New(rand.NewPCG(1, 2))
		p := newPool(strategy, "a", "b", "c", "d")
		var wg sync.WaitGroup
		var mu sync.Mutex
		var took []time.Duration
		bad, late, lateC := 0, 0, 0
		start := time.Now()
		for next := start; ; {
			next = next.Add(time.Duration(rnd.ExpFloat64() * float64(time.Millisecond)))
			time.Sleep(time.Until(next))
			at := time.Since(start)
			if at > time.Minute {
				break
			}
			b := p.Pick()
			o := behave(b.URL.Host, at)
			d := o.mean
			if d >= time.Millisecond {
				d = time.Duration(rnd.ExpFloat64() * float64(d))
			}
			r.requests++
			if at > 45*time.Second {
				late++
				if b.URL.Host == "c" {
					lateC++
				}
			}
			wg.Go(func() {
				time.Sleep(d)
				p.Answered(b, d, o.bad)
				p.Release(b)
				mu.Lock()
				defer mu.Unlock()
				took = append(took, d)
				if o.bad {
					bad++
				}
			})
		}
		wg.Wait()
		slices.Sort(took)
		r.p99 = took[len(took)*99/100]
		r.errors = float64(bad) / float64(len(took))
		r.lateToC = float64(lateC) / float64(late)
	})
	return r
}

// TestStrategies compares the strategies on backends that behave badly. The
// table of the README comes from its log.
func TestStrategies(t *testing.T) {
	const ms = time.Millisecond
	normal := outcome{2600 * time.Microsecond, false}
	fastError := outcome{200 * time.Microsecond, true}
	slow := outcome{100 * ms, false}
	when := func(bad outcome, until time.Duration) func(string, time.Duration) outcome {
		return func(host string, at time.Duration) outcome {
			if host == "c" && at < until {
				return bad
			}
			return normal
		}
	}
	for _, tc := range []struct {
		name   string
		behave func(string, time.Duration) outcome
		ok     func(result) bool // for peak_ewma
	}{
		{"all equal", when(normal, 0), func(r result) bool { return r.p99 < 15*ms && r.lateToC > 0.2 && r.lateToC < 0.3 }},
		{"c is 40 times slower", when(slow, time.Hour), func(r result) bool { return r.p99 < 15*ms }},
		{"c is slow until 20 s", when(slow, 20*time.Second), func(r result) bool { return r.p99 < 15*ms && r.lateToC > 0.15 && r.lateToC < 0.35 }},
		{"c answers 500 at once", when(fastError, time.Hour), func(r result) bool { return r.errors < 0.001 && r.p99 < 15*ms }},
		{"c answers 500 until 20 s", when(fastError, 20*time.Second), func(r result) bool { return r.errors < 0.001 && r.lateToC > 0.15 && r.lateToC < 0.35 }},
	} {
		for _, s := range []string{config.RoundRobin, config.LeastRequests, config.PeakEWMA} {
			r := simulate(t, s, tc.behave)
			t.Logf("%-25s %-15s p99 %6.1f ms, errors %6.2f %%, share of c after 45 s %4.1f %%", tc.name, s, r.p99.Seconds()*1000, r.errors*100, r.lateToC*100)
			if s == config.PeakEWMA && !tc.ok(r) {
				t.Errorf("%s: %+v", tc.name, r)
			}
		}
	}
}

func TestLatencyAverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(config.PeakEWMA, "a", "b", "c")
		a, b := p.backends[0], p.backends[1]
		is := func(what string, l float64, want float64) {
			t.Helper()
			if math.Abs(l-want) > 1e-9 {
				t.Errorf("%s: %v, want %v", what, l, want)
			}
		}
		at := func(b *Backend) float64 { return b.latency.at(time.Now(), -1) }
		is("mean without samples", p.meanLatency(time.Now()), 0)
		if order := p.Pick().URL.Host + p.Pick().URL.Host + p.Pick().URL.Host; order != "abc" {
			t.Errorf("picks without samples: %s", order)
		}
		for _, b := range p.backends {
			p.Release(b)
		}
		p.Answered(a, 3*time.Millisecond, true)
		is("a first error of the first backend", at(a), 0.003)
		a.latency = latency{}
		p.Answered(a, 100*time.Millisecond, false)
		is("first sample", at(a), 0.1)
		is("no sample", at(b), -1)
		time.Sleep(10 * time.Second)
		is("after 10 s", at(a), 0.1/math.E)
		p.Answered(a, 10*time.Millisecond, false)
		is("a lower sample", at(a), 0.1/math.E+0.01*(1-1/math.E))
		p.Answered(a, 200*time.Millisecond, false)
		is("a higher sample", at(a), 0.2)
		p.Answered(a, -1, true)
		is("an error with an unknown time", at(a), 0.4)
		p.Answered(a, -1, false)
		is("an unknown time", at(a), 0.4)
		p.Answered(b, time.Millisecond, true)
		is("a first error counts from the mean", at(b), 0.8)
		is("mean", p.meanLatency(time.Now()), 0.6)
		p.Failed(b, 2*time.Second, nil)
		is("a slow failure", at(b), 2)
		b.latency = latency{0.001, time.Now()}
		p.Failed(b, 0, nil)
		is("an error counts from the mean of the pool", at(b), 0.401)
		for range 10 {
			p.Failed(b, 0, nil)
		}
		is("the limit", at(b), 10)
		if st, _ := p.Status(); st[0].Latency != 400*time.Millisecond || st[2].Latency != 0 {
			t.Errorf("status %+v", st)
		}

		// c is unknown, so it gets one request, and then counts as the mean of
		// a (0.4 s) and b (10 s): 2 x 5.2 s is more than 25 x 0.4 s.
		var order string
		for range 26 {
			order += p.Pick().URL.Host
		}
		if want := "caaaaaaaaaaaaaaaaaaaaaaaaa"; order != want {
			t.Errorf("picks %s, want %s", order, want)
		}

		// The other strategies do not keep averages.
		q := newPool(config.RoundRobin, "a")
		q.Answered(q.backends[0], time.Second, false)
		if q.UsesLatency() || !p.UsesLatency() || !q.backends[0].latency.since.IsZero() {
			t.Error("only peak_ewma uses the latency")
		}
	})
}

// Some backends answer an error before they have the whole body. The time is
// not known then, but the error still counts. (Before the first good answer
// nothing better is known, so the test starts after it.)
func TestEarlyErrorsCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(config.PeakEWMA, "a", "b", "c")
		p.Answered(p.backends[0], 10*time.Millisecond, false)
		p.Answered(p.backends[1], 10*time.Millisecond, false)
		var wg sync.WaitGroup
		var bad atomic.Int64
		for range 8 {
			wg.Go(func() {
				for range 100 {
					b := p.Pick()
					if b.URL.Host == "c" {
						bad.Add(1)
						time.Sleep(200 * time.Microsecond)
						p.Answered(b, -1, true)
					} else {
						time.Sleep(10 * time.Millisecond)
						p.Answered(b, 10*time.Millisecond, false)
					}
					p.Release(b)
				}
			})
		}
		wg.Wait()
		if n := bad.Load(); n > 15 {
			t.Errorf("%d of 800 requests went to the backend that fails", n)
		} else {
			t.Logf("%d of 800 requests went to the backend that fails", n)
		}
	})
}

// With one request at a time a known backend always looks better than the mean.
// A new backend must get a request all the same.
func TestNewBackendGetsTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(config.PeakEWMA, "a", "b", "c")
		got := map[string]int{}
		took := map[string]time.Duration{"a": 9 * time.Millisecond, "b": 20 * time.Millisecond, "c": 5 * time.Millisecond}
		p.Answered(p.backends[0], took["a"], false)
		p.Answered(p.backends[1], took["b"], false)
		for range 100 {
			b := p.Pick()
			got[b.URL.Host]++
			time.Sleep(took[b.URL.Host])
			p.Answered(b, took[b.URL.Host], false)
			p.Release(b)
		}
		if got["c"] < 90 {
			t.Errorf("picks %v, want nearly all for the new and fastest backend", got)
		}
	})
}
