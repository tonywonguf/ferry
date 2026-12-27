package balance

import (
	"container/list"
	"context"
	"errors"
	"time"
)

const (
	// A request waits at most waitShort for a free slot while bursts come and
	// go. When the line was not empty for waitShort, the backends are
	// overloaded and waiting does not help: then it is only waitOverload.
	// The rule and the numbers are from "Fail at Scale" (Maurer, Facebook).
	waitShort    = 100 * time.Millisecond
	waitOverload = 5 * time.Millisecond
)

// ErrOverloaded means that no backend had a free slot in time.
var ErrOverloaded = errors.New("all backends are busy")

// line holds the requests that wait for a slot, the oldest first.
type line struct {
	waiters list.List // of *waiter
	since   time.Time // when the line was empty the last time
}

type waiter struct {
	tried []*Backend
	lease chan *Lease // gets one lease, and then the waiter is not in the line
}

// pickOrWait picks a backend or waits for one. The caller holds the mutex, and
// pickOrWait unlocks it.
func (p *Pool) pickOrWait(ctx context.Context, tried []*Backend) (*Lease, error) {
	// serveLine leaves no free slot while somebody waits, except one that no
	// waiter can use. So a new request does not overtake the line here.
	l, full := p.pick(tried)
	if l != nil || !full {
		p.mu.Unlock()
		if l == nil {
			return nil, ErrNoBackend
		}
		return l, nil
	}
	now := time.Now()
	if p.line.waiters.Len() == 0 {
		p.line.since = now
	}
	wait := waitShort
	if now.Sub(p.line.since) >= waitShort {
		wait = waitOverload
	}
	w := &waiter{tried: tried, lease: make(chan *Lease, 1)}
	place := p.line.waiters.PushBack(w)
	p.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	var err error
	select {
	case l := <-w.lease:
		return l, nil
	case <-timer.C:
		err = ErrOverloaded
	case <-ctx.Done():
		err = ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case l := <-w.lease: // it came at the last moment
		return l, nil
	default:
		p.line.waiters.Remove(place)
		if err == ErrOverloaded {
			p.stats.Refused++
		}
		return nil, err
	}
}

// serveLine gives free slots to the requests that wait. Everything that can
// free a slot or change the backends calls it.
func (p *Pool) serveLine() {
	for e := p.line.waiters.Front(); e != nil; {
		next := e.Next()
		w := e.Value.(*waiter)
		l, full := p.pick(w.tried)
		if l != nil {
			p.line.waiters.Remove(e)
			w.lease <- l
		} else if full && len(w.tried) == 0 {
			return // all backends are full
		}
		e = next
	}
}
