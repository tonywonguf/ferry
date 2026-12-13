// Package balance picks healthy backends and checks their health actively.
package balance

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

// Backend is one upstream server.
type Backend struct {
	URL      *url.URL
	healthy  atomic.Bool
	inflight atomic.Int64
}

// NewBackend returns a backend that starts healthy.
func NewBackend(u *url.URL) *Backend {
	b := &Backend{URL: u}
	b.healthy.Store(true)
	return b
}

// Healthy reports whether the backend may receive traffic.
func (b *Backend) Healthy() bool { return b.healthy.Load() }

// SetHealthy marks the backend up or down.
func (b *Backend) SetHealthy(v bool) { b.healthy.Store(v) }

// Inflight returns the number of requests currently using the backend.
func (b *Backend) Inflight() int64 { return b.inflight.Load() }

// Pool is a set of backends with a selection strategy.
type Pool struct {
	backends []*Backend
	strategy string
	next     atomic.Uint64
}

// NewPool builds a pool. An unknown or empty strategy means round robin.
func NewPool(strategy string, backends []*Backend) *Pool {
	return &Pool{backends: backends, strategy: strategy}
}

// Backends returns the pool members.
func (p *Pool) Backends() []*Backend { return p.backends }

// Pick returns a healthy backend and a release function that the caller must
// call when the request ends. ok is false when no backend is healthy.
func (p *Pool) Pick() (b *Backend, release func(), ok bool) {
	n := len(p.backends)
	if n == 0 {
		return nil, nil, false
	}
	if p.strategy == config.LeastRequests {
		start := int((p.next.Add(1) - 1) % uint64(n)) // rotate so ties spread out
		var bestLoad int64
		for i := 0; i < n; i++ {
			c := p.backends[(start+i)%n]
			if !c.Healthy() {
				continue
			}
			if l := c.inflight.Load(); b == nil || l < bestLoad {
				b, bestLoad = c, l
			}
		}
	} else {
		// One counter step per pick, then a scan from there. Taking a new
		// counter value per probe of the scan would let concurrent picks skip
		// the healthy backends and report "none healthy".
		start := int((p.next.Add(1) - 1) % uint64(n))
		for i := 0; i < n; i++ {
			c := p.backends[(start+i)%n]
			if c.Healthy() {
				b = c
				break
			}
		}
	}
	if b == nil {
		return nil, nil, false
	}
	b.inflight.Add(1)
	var once sync.Once
	return b, func() { once.Do(func() { b.inflight.Add(-1) }) }, true
}

// Probe checks one backend. A nil error means healthy.
type Probe func(ctx context.Context, b *Backend) error

// HTTPProbe returns a probe that does GET path and accepts 2xx responses.
func HTTPProbe(client *http.Client, path string) Probe {
	return func(ctx context.Context, b *Backend) error {
		u := *b.URL
		u.Path, u.RawQuery = path, ""
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
}

// Checker runs active health checks for one pool.
type Checker struct {
	pool      *Pool
	probe     Probe
	downAfter int
	upAfter   int
	timeout   time.Duration

	// OnChange, when set, is called after a backend is marked up or down,
	// with the error of the last probe (nil when it was marked up).
	OnChange func(b *Backend, healthy bool, err error)

	mu      sync.Mutex
	streaks map[*Backend]*streak
}

type streak struct{ fails, oks int }

// NewChecker marks a backend down after downAfter consecutive failures and up
// after upAfter consecutive successes. timeout bounds each probe (0 = none).
func NewChecker(p *Pool, probe Probe, downAfter, upAfter int, timeout time.Duration) *Checker {
	if downAfter < 1 {
		downAfter = 1
	}
	if upAfter < 1 {
		upAfter = 1
	}
	return &Checker{pool: p, probe: probe, downAfter: downAfter, upAfter: upAfter,
		timeout: timeout, streaks: map[*Backend]*streak{}}
}

// Check probes every backend once, concurrently, and waits for the results.
func (c *Checker) Check(ctx context.Context) {
	var wg sync.WaitGroup
	for _, b := range c.pool.backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx := ctx
			if c.timeout > 0 {
				var cancel context.CancelFunc
				pctx, cancel = context.WithTimeout(ctx, c.timeout)
				defer cancel()
			}
			c.record(b, c.probe(pctx, b))
		}()
	}
	wg.Wait()
}

func (c *Checker) record(b *Backend, err error) {
	c.mu.Lock()
	s := c.streaks[b]
	if s == nil {
		s = &streak{}
		c.streaks[b] = s
	}
	changed := false
	if err == nil {
		s.fails = 0
		s.oks++
		if !b.Healthy() && s.oks >= c.upAfter {
			b.SetHealthy(true)
			changed = true
		}
	} else {
		s.oks = 0
		s.fails++
		if b.Healthy() && s.fails >= c.downAfter {
			b.SetHealthy(false)
			changed = true
		}
	}
	c.mu.Unlock()
	if changed && c.OnChange != nil {
		c.OnChange(b, err == nil, err)
	}
}

// Run calls Check on every tick until ctx ends. The caller owns the clock.
func (c *Checker) Run(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			c.Check(ctx)
		}
	}
}
