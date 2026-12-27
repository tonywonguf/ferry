package balance

import (
	"math"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

const (
	// latencyTau is how fast an average forgets: after 10 s without news it is
	// 37 percent of what it was. Finagle and Linkerd use the same number.
	latencyTau = 10 * time.Second
	latencyMax = 10 * time.Second
	errorMin   = time.Millisecond // the cost of an error when nothing is known
)

// latency is the "peak EWMA" of one backend. It jumps to a higher sample at once
// and goes down slowly. So one slow answer is enough to send the next requests
// to other backends.
type latency struct {
	seconds float64
	since   time.Time // time of the last sample, zero if there is none
}

// at returns the average at the time now. It gets smaller also without new
// samples. Otherwise a backend that was slow one time would never get another
// request, and so never a new sample. unknown is the result without a sample.
func (l latency) at(now time.Time, unknown float64) float64 {
	if l.since.IsZero() {
		return unknown
	}
	return l.seconds * keep(now.Sub(l.since))
}

func keep(age time.Duration) float64 {
	return math.Exp(-max(age, 0).Seconds() / latencyTau.Seconds())
}

// meanLatency is the value for a backend that nobody has measured: the mean of
// the others, or 0 if there are none. It counts while the first request to the
// backend is open.
func (p *Pool) meanLatency(now time.Time) float64 {
	sum, n := 0.0, 0.0
	for _, b := range p.backends {
		if !b.latency.since.IsZero() {
			sum += b.latency.at(now, 0)
			n++
		}
	}
	return sum / max(n, 1)
}

// learn adds a sample. took is negative when the time is not known. An error
// counts as two times the average of the backend and of the pool, or more.
// Otherwise the backend that fails the fastest would look like the best one and
// get all requests.
func (p *Pool) learn(b *Backend, took time.Duration, bad bool) {
	if p.strategy != config.PeakEWMA || (took < 0 && !bad) {
		return
	}
	now := time.Now()
	mean := p.meanLatency(now)
	old := b.latency.at(now, mean)
	sample := took.Seconds()
	if bad {
		sample = max(sample, 2*old, 2*mean, errorMin.Seconds())
	}
	if sample < old && !b.latency.since.IsZero() {
		sample = old + sample*(1-keep(now.Sub(b.latency.since)))
	}
	b.latency = latency{min(sample, latencyMax.Seconds()), now}
}
