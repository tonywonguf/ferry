// Package openloop is an open-loop load generator. Requests arrive on a
// Poisson schedule that does not depend on the answers, and the latency of a
// request counts from the time it was due. A slow server therefore gets the
// same load as a fast one, and a stall shows in the tail (no coordinated
// omission).
//
// The generator spins on the clock instead of sleeping. Go timers and
// epoll_wait can fire a millisecond late, which is more than a proxy adds.
// Result.LateP99 is the time from due to sent: it shows how much of a latency
// is the generator itself.
//
// Two engines: HTTP/1.1 on raw sockets (h1_linux.go) and HTTP/2 on net/http
// (h2.go).
package openloop

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// Config describes one run.
type Config struct {
	Addr     string // host:port
	Path     string
	Header   [][2]string
	Body     string // makes the HTTP/1.1 engine send POST with this body
	Proto    string // "h1", "h2" (TLS) or "h2c"
	GRPC     bool   // gRPC-shaped POST; needs h2 or h2c
	Conns    int
	Threads  int     // generator threads of the HTTP/1.1 engine
	Rate     float64 // requests per second; 0 means closed loop
	Duration time.Duration
	Warmup   time.Duration // requests due before this are not counted
	Grace    time.Duration // how long to wait for answers after the end
	SLO      time.Duration // a 2xx answer within SLO counts as good
	Seed     uint64
}

// Result holds one run. Latencies are of 2xx answers, in microseconds.
type Result struct {
	Proto      string        `json:"proto"`
	GRPC       bool          `json:"grpc,omitempty"`
	Conns      int           `json:"conns"`
	Rate       float64       `json:"rate"`
	Seconds    float64       `json:"seconds"`
	All        int64         `json:"all"`        // requests sent, with the warm-up
	Due        int64         `json:"due"`        // requests of the measured window
	OK         int64         `json:"ok"`         // 2xx answers
	Errors     int64         `json:"errors"`     // broken connections and bad answers
	Unfinished int64         `json:"unfinished"` // no answer at the end of Grace
	Codes      map[int]int64 `json:"codes"`
	RPS        float64       `json:"rps"`  // 2xx answers per second that arrived before the end
	Good       float64       `json:"good"` // 2xx answers within SLO per second
	P50        float64       `json:"p50_us"`
	P90        float64       `json:"p90_us"`
	P99        float64       `json:"p99_us"`
	P999       float64       `json:"p999_us"`
	Max        float64       `json:"max_us"`
	LateP99    float64       `json:"late_p99_us"` // due to sent, 99th percentile
}

// tally is what one generator thread collected.
type tally struct {
	all, due, errors, unfinished int64
	inTime                       int64 // 2xx answers before the end of the run
	codes                        map[int]int64
	lat, late                    []time.Duration
}

// done records an answer. inTime is false for an answer that came after the
// end of the run: it has a latency, but it is no throughput.
func (t *tally) done(code int, lat time.Duration, inTime bool) {
	t.codes[code]++
	if code >= 200 && code <= 299 {
		t.lat = append(t.lat, lat)
		if inTime {
			t.inTime++
		}
	}
}

// gaps returns the time between arrivals: exponential with the given mean.
func gaps(rate float64, seed, stream uint64) func() time.Duration {
	r := rand.New(rand.NewPCG(seed, stream))
	mean := float64(time.Second) / rate
	return func() time.Duration { return time.Duration(r.ExpFloat64() * mean) }
}

func summarize(c Config, ts []*tally) *Result {
	r := &Result{Proto: c.Proto, GRPC: c.GRPC, Conns: c.Conns, Rate: c.Rate, Seconds: c.Duration.Seconds(), Codes: map[int]int64{}}
	var lat, late []time.Duration
	var inTime int64
	for _, t := range ts {
		r.All += t.all
		inTime += t.inTime
		r.Due += t.due
		r.Errors += t.errors
		r.Unfinished += t.unfinished
		for k, v := range t.codes {
			r.Codes[k] += v
		}
		lat, late = append(lat, t.lat...), append(late, t.late...)
	}
	slices.Sort(lat)
	slices.Sort(late)
	r.OK = int64(len(lat))
	r.RPS = float64(inTime) / r.Seconds
	good, _ := slices.BinarySearch(lat, c.SLO+1)
	r.Good = float64(good) / r.Seconds
	r.P50, r.P90, r.P99, r.P999, r.Max = quantile(lat, .5), quantile(lat, .9), quantile(lat, .99), quantile(lat, .999), quantile(lat, 1)
	r.LateP99 = quantile(late, .99)
	return r
}

// quantile returns the nearest-rank q-quantile of sorted, in microseconds.
func quantile(sorted []time.Duration, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return float64(sorted[max(i, 0)]) / float64(time.Microsecond)
}
