package balance

import (
	"context"
	"sync"
	"time"
)

// Check configures the active health checks of a pool.
type Check struct {
	Probe     Probe
	Interval  time.Duration
	Timeout   time.Duration // for one probe
	DownAfter int           // failed checks in a row that mark a backend down
	UpAfter   int           // good checks in a row that mark it up
}

// RunChecks checks the backends at each interval until ctx ends. New settings
// apply at once and do not start the interval again, so many reloads cannot
// keep the checks from running.
func (p *Pool) RunChecks(ctx context.Context) {
	last := time.Now()
	for {
		p.mu.Lock()
		interval := p.check.Interval
		p.mu.Unlock()
		t := time.NewTimer(time.Until(last.Add(interval)))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-p.updated:
			t.Stop()
		case <-t.C:
			last = time.Now()
			p.CheckAll(ctx)
		}
	}
}

// CheckAll checks every backend one time, all at once, and waits.
func (p *Pool) CheckAll(ctx context.Context) {
	p.mu.Lock()
	c, backends := p.check, p.backends
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, b := range backends {
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, c.Timeout)
			defer cancel()
			err := c.Probe(pctx, b)
			if ctx.Err() != nil {
				return // ferry stopped the check, so it says nothing about b
			}
			if p.checked(b, c, err) && p.OnChange != nil {
				p.OnChange(b, err == nil, err)
			}
		})
	}
	wg.Wait()
}

// checked notes the result of a health check and reports a change.
func (p *Pool) checked(b *Backend, c Check, err error) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := b.up
	if err != nil {
		b.goodChecks = 0
		if b.badChecks++; b.badChecks >= c.DownAfter {
			b.up = false
		}
	} else {
		b.badChecks = 0
		if b.goodChecks++; b.goodChecks >= c.UpAfter && !b.up {
			b.up, b.failures = true, 0
		}
	}
	if b.up == was {
		return false
	}
	p.serveLine()
	return true
}
