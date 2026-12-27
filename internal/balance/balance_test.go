package balance

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

func urls(names ...string) []*url.URL {
	var out []*url.URL
	for _, n := range names {
		out = append(out, &url.URL{Scheme: "http", Host: n})
	}
	return out
}

func newPool(strategy string, names ...string) *Pool {
	return NewPool(Settings{Strategy: strategy, Backends: urls(names...), Check: Check{DownAfter: 1, UpAfter: 1}})
}

func (p *Pool) setDown(names ...string) {
	for _, b := range p.backends {
		b.up = !slices.Contains(names, b.URL.Host)
	}
}

// get picks a backend, or returns nil.
func (p *Pool) get(tried ...*Backend) *Lease {
	var l *Lease
	if tried == nil {
		l, _ = p.Pick(context.Background())
	} else {
		l, _ = p.Retry(context.Background(), tried)
	}
	return l
}

// on returns a lease for a backend that nobody picked.
func (p *Pool) on(b *Backend) *Lease { return &Lease{Backend: b, pool: p} }

// picks makes n requests one after the other and counts the backends.
func picks(p *Pool, n int) map[string]int {
	got := map[string]int{}
	for range n {
		l := p.get()
		got[l.Backend.URL.Host]++
		l.Release()
	}
	return got
}

func TestRoundRobin(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b", "c")
	var order string
	for range 7 {
		order += p.get().Backend.URL.Host // still open, but round robin does not care
	}
	if order != "abcabca" {
		t.Errorf("order %s", order)
	}
	// The backends that are left share the requests of one that is down.
	p.setDown("b")
	if got := picks(p, 100); got["a"] != 50 || got["c"] != 50 {
		t.Errorf("with b down: %v, want 50 for a and c", got)
	}
}

func TestLeastRequests(t *testing.T) {
	p := newPool(config.LeastRequests, "a", "b", "c")
	a, b, c := p.get(), p.get(), p.get()
	if a.Backend.URL.Host+b.Backend.URL.Host+c.Backend.URL.Host != "abc" {
		t.Fatal("three open requests must use three backends")
	}
	b.Answered(0, false) // still open: the client reads the answer
	if a.Release(); p.get().Backend != a.Backend {
		t.Error("want a, the only idle one")
	}
	b.Release()
	b.Release() // the second call does nothing
	p.setDown("b")
	c.Release()
	if got := p.get().Backend; got != c.Backend {
		t.Errorf("got %s, want c: b is idle but down", got.URL.Host)
	}
	if st, _ := p.Status(); st[0].Open != 1 || st[1].Open != 0 || st[2].Open != 1 {
		t.Errorf("open requests: %+v", st)
	}
}

func TestAllDownMeansAllUsed(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b")
	p.setDown("a", "b")
	if got := picks(p, 10); got["a"] != 5 || got["b"] != 5 {
		t.Errorf("got %v, want both", got)
	}
	if l, err := newPool("").Pick(context.Background()); l != nil || err != ErrNoBackend {
		t.Errorf("empty pool: %v %v", l, err)
	}
}

func TestRetryPicksAnother(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b", "c")
	a := p.get().Backend
	b := p.get(a).Backend
	c := p.get(a, b).Backend
	if a == b || b == c || a == c {
		t.Error("a retry must use another backend")
	}
	if got := p.get(a, b, c); got != nil {
		t.Errorf("got %s, want none", got.Backend.URL.Host)
	}
	p.setDown("b")
	if got := p.get(a, c); got != nil {
		t.Errorf("got %s, which is down", got.Backend.URL.Host)
	}
	if _, st := p.Status(); st != (Stats{Repeated: 2}) {
		t.Errorf("stats %+v, want 2 repeats", st)
	}
}

// Whatever happens, the repeats stay under 0.2 for each request plus 100.
func TestRetryBudget(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b", "c")
	repeats, denied := 0, uint64(0)
	const requests = 10_000
	for range requests {
		tried := []*Backend{p.get().Backend}
		for len(tried) < 3 {
			l := p.get(tried...)
			if l == nil {
				denied++
				break
			}
			repeats++
			tried = append(tried, l.Backend)
		}
	}
	if bound := requests/5 + 100; repeats > bound || repeats < bound-2 {
		t.Errorf("%d repeats, want at most %d and nearly that", repeats, bound)
	}
	if _, st := p.Status(); st.Repeated != uint64(repeats) || st.NoBudget != denied || denied == 0 {
		t.Errorf("stats %+v", st)
	}
	// Good times refill the reserve, but not above 100.
	picks(p, 5000)
	n := 0
	for a := p.get().Backend; p.get(a) != nil; n++ {
	}
	if n != 100 {
		t.Errorf("%d repeats after a quiet time, want 100", n)
	}
}

func TestFailuresInARow(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b")
	var events []string
	p.OnChange = func(b *Backend, up bool, err error) {
		events = append(events, fmt.Sprintf("%s %v %v", b.URL.Host, up, err))
	}
	a, gone := p.backends[0], errors.New("gone")
	fail := func(n int) {
		for range n {
			p.on(a).Failed(0, gone)
		}
	}
	fail(4)
	p.on(a).Answered(0, false)
	fail(4)
	if !a.up || events != nil {
		t.Fatalf("up %v, events %v: an answer in between must reset the count", a.up, events)
	}
	fail(3)
	if a.up || !reflect.DeepEqual(events, []string{"a false gone"}) {
		t.Fatalf("up %v, events %v, want one event", a.up, events)
	}
	p.on(a).Answered(0, false) // a late answer is not a health check
	if a.up {
		t.Error("an answer marked the backend up")
	}
	// The count starts again after the backend came back.
	p.checked(a, p.check, nil)
	if fail(4); !a.up {
		t.Error("down after 4 failures")
	}
}

// Good checks from before the failures must not bring the backend back.
func TestUpNeedsNewChecks(t *testing.T) {
	p := newPool("", "a", "b")
	c := Check{DownAfter: 1, UpAfter: 2}
	a := p.backends[0]
	for range 10 {
		p.checked(a, c, nil)
	}
	for range 5 {
		p.on(a).Failed(0, errors.New("x"))
	}
	if p.checked(a, c, nil); a.up {
		t.Error("up after one good check")
	}
	if !p.checked(a, c, nil) || !a.up {
		t.Error("not up after two good checks")
	}
}

func TestCheckThresholds(t *testing.T) {
	p := newPool("", "a")
	c := Check{DownAfter: 3, UpAfter: 2}
	a := p.backends[0]
	bad := errors.New("bad")
	was := true
	for i, step := range []struct {
		err error
		up  bool
	}{{bad, true}, {bad, true}, {nil, true}, {bad, true}, {bad, true}, {bad, false}, {bad, false}, {nil, false}, {bad, false}, {nil, false}, {nil, true}, {nil, true}} {
		if changed := p.checked(a, c, step.err); a.up != step.up || changed != (step.up != was) {
			t.Fatalf("step %d: up %v changed %v, want up %v", i, a.up, changed, step.up)
		}
		was = step.up
	}
}

func TestCheckAll(t *testing.T) {
	p := newPool("", "good", "bad", "slow")
	var mu sync.Mutex
	events := map[string]error{}
	p.OnChange = func(b *Backend, up bool, err error) {
		mu.Lock()
		defer mu.Unlock()
		events[fmt.Sprintf("%s %v", b.URL.Host, up)] = err
	}
	bad := errors.New("bad")
	probe := func(ctx context.Context, b *Backend) error {
		switch b.URL.Host {
		case "bad":
			return bad
		case "slow":
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	p.check = Check{Probe: probe, Timeout: 10 * time.Millisecond, DownAfter: 1, UpAfter: 1}
	p.CheckAll(context.Background())
	if want := map[string]error{"bad false": bad, "slow false": context.DeadlineExceeded}; !reflect.DeepEqual(events, want) {
		t.Errorf("events %v, want %v", events, want)
	}
	// A check that ferry stops itself says nothing about the backend.
	p.setDown()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.CheckAll(ctx)
	if !p.backends[2].up {
		t.Error("a canceled check marked the backend down")
	}
}

// Reloads must not move the next check away.
func TestManyUpdatesDoNotStopChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int64
		s := Settings{Backends: urls("a"), Check: Check{
			Probe:    func(context.Context, *Backend) error { checks.Add(1); return nil },
			Interval: 2 * time.Second, Timeout: time.Second, DownAfter: 1, UpAfter: 1}}
		p := NewPool(s)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go p.RunChecks(ctx)
		for range 1000 { // 100 s
			time.Sleep(100 * time.Millisecond)
			p.Update(s)
		}
		if n := checks.Load(); n < 45 || n > 50 {
			t.Errorf("%d checks in 100 s, want about 50", n)
		}
		s.Check.Interval = time.Hour
		p.Update(s)
		synctest.Wait()
		checks.Store(0)
		time.Sleep(time.Minute)
		if n := checks.Load(); n != 0 {
			t.Errorf("%d checks after the interval changed to 1 h", n)
		}
		s.Check.Interval = time.Second
		p.Update(s)
		time.Sleep(time.Second)
		if n := checks.Load(); n < 1 {
			t.Error("the shorter interval did not apply at once")
		}
	})
}

func TestUpdateKeepsState(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b")
	a, b := p.backends[0], p.backends[1]
	p.setDown("a")
	use := p.get() // b
	p.Update(Settings{Strategy: config.LeastRequests, Backends: urls("c", "b", "a", "b")})
	if p.backends[1] != b || p.backends[2] != a || a.up || b.open != 1 {
		t.Error("a backend with the same URL lost its state")
	}
	if p.backends[3] == b || !p.backends[0].up || !p.backends[3].up || p.strategy != config.LeastRequests {
		t.Error("new entries must start fresh and up")
	}
	use.Release() // a request that began before the update
	if st, _ := p.Status(); len(st) != 4 || st[1] != (Status{URL: "http://b", Up: true}) || st[2] != (Status{URL: "http://a"}) {
		t.Errorf("status %+v", st)
	}
}

// Many goroutines do everything at the same time. In the end nothing is open
// and no slot is taken.
func TestConcurrentUse(t *testing.T) {
	for _, strategy := range []string{config.RoundRobin, config.LeastRequests, config.PeakEWMA} {
		for _, limit := range []int{0, 2} {
			p := newPool(strategy, "a", "b", "c")
			p.limit = limit
			var wg sync.WaitGroup
			var wrong atomic.Int64
			for range 8 {
				wg.Go(func() {
					for range 5000 {
						ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(200))*time.Microsecond)
						l, err := p.Pick(ctx)
						if err != nil {
							if limit == 0 || err != ErrOverloaded && err != context.DeadlineExceeded {
								wrong.Add(1)
							}
							cancel()
							continue
						}
						if rand.IntN(2) == 0 {
							l.SlowUpload()
						}
						if rand.IntN(2) == 0 {
							l.Uploaded()
						}
						switch rand.IntN(4) {
						case 0:
							l.Failed(0, errors.New("x"))
							if o, err := p.Retry(ctx, []*Backend{l.Backend}); err == nil {
								o.Release()
							}
						case 1:
							p.checked(l.Backend, Check{DownAfter: 1, UpAfter: 1}, nil)
						case 2:
							l.Answered(time.Millisecond, false)
						}
						l.Release()
						cancel()
					}
				})
			}
			wg.Go(func() {
				for i := range 500 {
					names := []string{"a", "b", "c"}
					p.Update(Settings{Strategy: strategy, MaxInflight: limit, Backends: urls(names[:1+i%3]...), Check: Check{DownAfter: 1, UpAfter: 1}})
				}
			})
			wg.Wait()
			st, stats := p.Status()
			for _, s := range st {
				if s.Open != 0 || s.Busy != 0 {
					t.Errorf("%s, limit %d: %d open, %d busy on %s at the end", strategy, limit, s.Open, s.Busy, s.URL)
				}
			}
			if wrong.Load() != 0 || stats.Waiting != 0 {
				t.Errorf("%s, limit %d: %d requests got no backend, %d still wait", strategy, limit, wrong.Load(), stats.Waiting)
			}
		}
	}
}
