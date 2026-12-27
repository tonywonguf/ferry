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

// picks makes n requests one after the other and counts the backends.
func picks(p *Pool, n int) map[string]int {
	got := map[string]int{}
	for range n {
		b := p.Pick()
		got[b.URL.Host]++
		p.Release(b)
	}
	return got
}

func TestRoundRobin(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b", "c")
	var order string
	for range 7 {
		order += p.Pick().URL.Host // still open, but round robin does not care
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
	a, b, c := p.Pick(), p.Pick(), p.Pick()
	if a.URL.Host+b.URL.Host+c.URL.Host != "abc" {
		t.Fatal("three open requests must use three backends")
	}
	p.Release(b)
	if got := p.Pick(); got != b {
		t.Errorf("got %s, want b, the only idle one", got.URL.Host)
	}
	p.setDown("b")
	p.Release(b)
	if got := p.Pick(); got != a {
		t.Errorf("got %s, want a: b is idle but down", got.URL.Host)
	}
}

func TestAllDownMeansAllUsed(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b")
	p.setDown("a", "b")
	if got := picks(p, 10); got["a"] != 5 || got["b"] != 5 {
		t.Errorf("got %v, want both", got)
	}
	if b := newPool("").Pick(); b != nil {
		t.Errorf("empty pool: %v", b)
	}
}

func TestRetryPicksAnother(t *testing.T) {
	p := newPool(config.RoundRobin, "a", "b", "c")
	a := p.Pick()
	b := p.Retry([]*Backend{a})
	c := p.Retry([]*Backend{a, b})
	if a == b || b == c || a == c {
		t.Error("a retry must use another backend")
	}
	if got := p.Retry([]*Backend{a, b, c}); got != nil {
		t.Errorf("got %s, want none", got.URL.Host)
	}
	p.setDown("b")
	if got := p.Retry([]*Backend{a, c}); got != nil {
		t.Errorf("got %s, which is down", got.URL.Host)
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
		tried := []*Backend{p.Pick()}
		for len(tried) < 3 {
			b := p.Retry(tried)
			if b == nil {
				denied++
				break
			}
			repeats++
			tried = append(tried, b)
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
	for a := p.Pick(); p.Retry([]*Backend{a}) != nil; n++ {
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
			p.Failed(a, 0, gone)
		}
	}
	fail(4)
	p.Answered(a, 0, false)
	fail(4)
	if !a.up || events != nil {
		t.Fatalf("up %v, events %v: an answer in between must reset the count", a.up, events)
	}
	fail(3)
	if a.up || !reflect.DeepEqual(events, []string{"a false gone"}) {
		t.Fatalf("up %v, events %v, want one event", a.up, events)
	}
	p.Answered(a, 0, false) // a late answer is not a health check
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
		p.Failed(a, 0, errors.New("x"))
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
	p.Pick() // b
	p.Update(Settings{Strategy: config.LeastRequests, Backends: urls("c", "b", "a", "b")})
	if p.backends[1] != b || p.backends[2] != a || a.up || b.open != 1 {
		t.Error("a backend with the same URL lost its state")
	}
	if p.backends[3] == b || !p.backends[0].up || !p.backends[3].up || p.strategy != config.LeastRequests {
		t.Error("new entries must start fresh and up")
	}
	p.Release(b) // a request that began before the update
	if st, _ := p.Status(); len(st) != 4 || st[1] != (Status{"http://b", true, 0, 0}) || st[2] != (Status{"http://a", false, 0, 0}) {
		t.Errorf("status %+v", st)
	}
}

// Many goroutines do everything at the same time. In the end nothing is open.
func TestConcurrentUse(t *testing.T) {
	for _, strategy := range []string{config.RoundRobin, config.LeastRequests, config.PeakEWMA} {
		p := newPool(strategy, "a", "b", "c")
		var wg sync.WaitGroup
		var wrong atomic.Int64
		for range 8 {
			wg.Go(func() {
				for range 5000 {
					b := p.Pick()
					if b == nil {
						wrong.Add(1)
						continue
					}
					switch rand.IntN(4) {
					case 0:
						p.Failed(b, 0, errors.New("x"))
						if o := p.Retry([]*Backend{b}); o != nil {
							p.Release(o)
						}
					case 1:
						p.checked(b, Check{DownAfter: 1, UpAfter: 1}, nil)
					default:
						p.Answered(b, 0, false)
					}
					p.Release(b)
				}
			})
		}
		wg.Go(func() {
			for i := range 500 {
				names := []string{"a", "b", "c"}
				p.Update(Settings{Strategy: strategy, Backends: urls(names[:1+i%3]...), Check: Check{DownAfter: 1, UpAfter: 1}})
			}
		})
		wg.Wait()
		st, _ := p.Status()
		for _, s := range st {
			if s.Open != 0 {
				t.Errorf("%s: %d requests open on %s at the end", strategy, s.Open, s.URL)
			}
		}
		if wrong.Load() != 0 {
			t.Errorf("%s: %d requests got no backend", strategy, wrong.Load())
		}
	}
}
