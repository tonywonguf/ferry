// Package balance keeps the state of a pool of backends: which ones are up,
// which one gets the next request, and how many attempts may be repeated.
package balance

import (
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

const (
	// failuresToDown is the number of failures in a row that marks a backend
	// down at once, before a health check sees the problem.
	failuresToDown = 5

	// Each request adds retryRatio tokens and each repeat takes one. So for R
	// requests there are at most retryRatio*R + retryReserve repeats, whatever
	// the backends do. The reserve covers the requests that are open on a
	// backend at the moment it dies.
	retryRatio   = 0.2
	retryReserve = 100
)

// Backend is one upstream server. Its pool guards the fields below URL.
type Backend struct {
	URL *url.URL

	up   bool
	open int    // requests that use the backend, until their handlers end
	turn uint64 // when it was picked the last time, as a count of picks

	latency latency // only for peak_ewma

	failures              int // failed requests in a row
	goodChecks, badChecks int // health checks in a row
}

// Settings are the parts of a pool that a reload can change.
type Settings struct {
	Strategy string
	Backends []*url.URL
	Check    Check
}

// Pool is a set of backends. One mutex guards all of its state.
type Pool struct {
	// OnChange, when set, is called after a backend is marked up or down, with
	// the error that marked it down.
	OnChange func(b *Backend, up bool, err error)

	mu       sync.Mutex
	strategy string
	check    Check
	backends []*Backend // replaced as a whole, so a copy of the slice stays valid
	picks    uint64
	tokens   float64
	stats    Stats
	updated  chan struct{} // tells RunChecks about new settings
}

// Stats counts what happened to failed attempts.
type Stats struct {
	Repeated uint64 // attempts that were repeated
	NoBudget uint64 // attempts that were not, because the budget was empty
}

// NewPool returns a pool whose backends are up.
func NewPool(s Settings) *Pool {
	p := &Pool{tokens: retryReserve, updated: make(chan struct{}, 1)}
	p.Update(s)
	return p
}

// Update changes the settings. A backend with the same URL keeps its state.
func (p *Pool) Update(s Settings) {
	p.mu.Lock()
	defer p.mu.Unlock()
	known := map[string]*Backend{}
	for _, b := range p.backends {
		known[b.URL.String()] = b
	}
	var next []*Backend
	for _, u := range s.Backends {
		b := known[u.String()]
		if b == nil || slices.Contains(next, b) {
			b = &Backend{URL: u, up: true}
		}
		next = append(next, b)
	}
	p.strategy, p.check, p.backends = s.Strategy, s.Check, next
	select {
	case p.updated <- struct{}{}:
	default:
	}
}

// Pick returns the backend for a new request, or nil when the pool is empty.
// The caller must call Release when it is done with the backend.
func (p *Pool) Pick() *Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens = min(p.tokens+retryRatio, retryReserve)
	return p.pick(nil)
}

// Retry returns another backend for a request that failed on the backends in
// tried. It returns nil when there is none, or when the budget is empty.
func (p *Pool) Retry(tried []*Backend) *Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tokens < 1 {
		p.stats.NoBudget++
		return nil
	}
	b := p.pick(tried)
	if b != nil {
		p.tokens--
		p.stats.Repeated++
	}
	return b
}

// pick chooses a backend that is up and not in tried. If no backend is up, it
// uses all of them: a wrong health check must not turn away requests that the
// backends could answer.
func (p *Pool) pick(tried []*Backend) *Backend {
	var now time.Time
	var unknown float64
	if p.strategy == config.PeakEWMA {
		now = time.Now()
		if unknown = p.meanLatency(now); unknown == 0 {
			unknown = 1 // nobody has a sample, so only the open requests count
		}
	}
	cost := func(b *Backend) float64 {
		switch p.strategy {
		case config.LeastRequests:
			return float64(b.open)
		case config.PeakEWMA:
			if b.latency.since.IsZero() && b.open == 0 {
				return 0 // one request finds out how fast it is
			}
			return b.latency.at(now, unknown) * float64(b.open+1)
		}
		return 0 // round robin: only the turn decides
	}
	someUp := slices.ContainsFunc(p.backends, func(b *Backend) bool { return b.up })
	var best *Backend
	var bestCost float64
	for _, b := range p.backends {
		if (someUp && !b.up) || slices.Contains(tried, b) {
			continue
		}
		// The lowest cost wins, then the one that was not picked for longer.
		if c := cost(b); best == nil || c < bestCost || (c == bestCost && b.turn < best.turn) {
			best, bestCost = b, c
		}
	}
	if best != nil {
		p.picks++
		best.turn = p.picks
		best.open++
	}
	return best
}

// Release ends the use of a backend that Pick returned.
func (p *Pool) Release(b *Backend) {
	p.mu.Lock()
	b.open--
	p.mu.Unlock()
}

// UsesLatency reports whether the strategy needs the time of each answer.
// Without it ferry can save two clock reads for each request.
func (p *Pool) UsesLatency() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.strategy == config.PeakEWMA
}

// Answered notes that a backend sent a response, with any status code. took is
// the time from the end of the request to the response header, or negative if
// it is not known. bad means a 5xx.
func (p *Pool) Answered(b *Backend, took time.Duration, bad bool) {
	p.mu.Lock()
	b.failures = 0
	p.learn(b, took, bad)
	p.mu.Unlock()
}

// Failed notes that an attempt got no response because of the backend.
func (p *Pool) Failed(b *Backend, took time.Duration, err error) {
	p.mu.Lock()
	b.failures++
	p.learn(b, took, true)
	down := b.up && b.failures >= failuresToDown
	if down {
		b.up, b.goodChecks = false, 0
	}
	p.mu.Unlock()
	if down && p.OnChange != nil {
		p.OnChange(b, false, err)
	}
}

// Status is the state of one backend for the metrics page.
type Status struct {
	URL     string
	Up      bool
	Open    int
	Latency time.Duration // the average of peak_ewma, or 0
}

// Status returns the state of the backends and the counters.
func (p *Pool) Status() ([]Status, Stats) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var out []Status
	for _, b := range p.backends {
		out = append(out, Status{b.URL.String(), b.up, b.open, time.Duration(b.latency.at(now, 0) * float64(time.Second))})
	}
	return out, p.stats
}
