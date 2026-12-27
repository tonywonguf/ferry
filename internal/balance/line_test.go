package balance

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

type overload struct {
	good    float64 // answers in time, as a share of what the backends can do
	refused float64 // share of the requests
	p50     time.Duration
	p99     time.Duration
}

// overloadRun sends requests for 10 s through the real pool to two simulated
// backends, in virtual time. Each backend has a number of workers, and the
// service times are exponential. The arrivals do not wait for answers. In time
// means 100 ms plus 4 service times. The first 2 s do not count.
func overloadRun(t *testing.T, workers int, service time.Duration, limit int, load float64) (r overload) {
	synctest.Test(t, func(t *testing.T) {
		rnd := rand.New(rand.NewPCG(3, 4))
		p := newPool(config.LeastRequests, "a", "b")
		p.limit = limit
		free := map[string]chan bool{"a": make(chan bool, workers), "b": make(chan bool, workers)}
		capacity := 2 * float64(workers) / service.Seconds()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var took []time.Duration
		due, good, refused := 0, 0, 0
		const warm, end = 2 * time.Second, 10 * time.Second
		start := time.Now()
		for next := start; ; {
			next = next.Add(time.Duration(rnd.ExpFloat64() / (load * capacity) * float64(time.Second)))
			time.Sleep(time.Until(next))
			at := time.Since(start)
			if at > end {
				break
			}
			counts := at > warm
			if counts {
				due++
			}
			work := time.Duration(rnd.ExpFloat64() * float64(service))
			wg.Go(func() {
				arrived := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				l, err := p.Pick(ctx)
				if err != nil {
					mu.Lock()
					defer mu.Unlock()
					if counts {
						refused++
					}
					return
				}
				w := free[l.Backend.URL.Host]
				w <- true
				time.Sleep(work)
				<-w
				l.Answered(0, false)
				l.Release()
				if d := time.Since(arrived); counts {
					mu.Lock()
					defer mu.Unlock()
					took = append(took, d)
					if d <= 100*time.Millisecond+4*service {
						good++
					}
				}
			})
		}
		wg.Wait()
		slices.Sort(took)
		r = overload{
			good:    float64(good) / (end - warm).Seconds() / (capacity * min(load, 1)),
			refused: float64(refused) / float64(due),
			p50:     took[len(took)/2],
			p99:     took[len(took)*99/100],
		}
	})
	return r
}

// TestOverload shows what max_inflight does under and over the capacity of the
// backends. The table of the README comes from its log.
func TestOverload(t *testing.T) {
	for _, tc := range []struct {
		workers   int
		service   time.Duration
		limit     int // for each backend
		load      float64
		good      float64 // at least
		refused   float64 // at most
		unlimited bool
	}{
		{8, 5 * time.Millisecond, 12, 0.7, 0.97, 0.001, false},
		{8, 5 * time.Millisecond, 12, 0.9, 0.95, 0.01, false},
		{8, 5 * time.Millisecond, 0, 2, 0, 0, true},
		{8, 5 * time.Millisecond, 8, 2, 0.95, 0.52, false},
		{8, 5 * time.Millisecond, 12, 2, 0.95, 0.52, false},
		{8, 5 * time.Millisecond, 24, 2, 0.95, 0.52, false},
		{8, 5 * time.Millisecond, 12, 3, 0.95, 0.69, false},
		{2, 10 * time.Millisecond, 3, 0.7, 0.95, 0.03, false},
		{2, 10 * time.Millisecond, 3, 3, 0.85, 0.75, false},
		{64, 50 * time.Millisecond, 96, 0.9, 0.95, 0.001, false},
		{64, 50 * time.Millisecond, 96, 3, 0.95, 0.69, false}, // the service time is no reason to refuse
	} {
		r := overloadRun(t, tc.workers, tc.service, tc.limit, tc.load)
		t.Logf("%2d workers, %4v, max_inflight %2d, load %.1f: good %5.1f %%, refused %4.1f %%, p50 %6.1f ms, p99 %6.1f ms",
			tc.workers, tc.service, tc.limit, tc.load, r.good*100, r.refused*100, r.p50.Seconds()*1000, r.p99.Seconds()*1000)
		if tc.unlimited {
			if r.good > 0.1 {
				t.Errorf("without a limit %.0f %% are good: this test cannot show an effect", r.good*100)
			}
		} else if r.good < tc.good || r.refused > tc.refused {
			t.Errorf("%+v: %+v", tc, r)
		}
	}
}

func TestLine(t *testing.T) {
	run := func(name string, f func(t *testing.T, p *Pool)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newPool(config.RoundRobin, "a", "b")
				p.limit = 1
				f(t, p)
			})
		})
	}
	// ask waits in the background and notes when and how the request ends.
	type end struct {
		lease *Lease
		err   error
		after time.Duration
	}
	ask := func(p *Pool, ctx context.Context, tried ...*Backend) chan end {
		c := make(chan end, 1)
		go func() {
			start := time.Now()
			var l *Lease
			var err error
			if tried != nil {
				l, err = p.Retry(ctx, tried)
			} else {
				l, err = p.Pick(ctx)
			}
			c <- end{l, err, time.Since(start)}
		}()
		synctest.Wait()
		return c
	}
	bg := context.Background()

	run("first in, first out", func(t *testing.T, p *Pool) {
		a, b := p.get(), p.get()
		first, second := ask(p, bg), ask(p, bg)
		if _, st := p.Status(); st.Waiting != 2 {
			t.Fatalf("%d wait, want 2", st.Waiting)
		}
		time.Sleep(20 * time.Millisecond)
		b.Answered(0, false)
		if e := <-first; e.err != nil || e.lease.Backend != b.Backend || e.after != 20*time.Millisecond {
			t.Errorf("first: %+v", e)
		}
		time.Sleep(20 * time.Millisecond)
		a.Release() // the client left before the answer
		if e := <-second; e.err != nil || e.lease.Backend != a.Backend || e.after != 40*time.Millisecond {
			t.Errorf("second: %+v", e)
		}
	})
	run("short and long overload", func(t *testing.T, p *Pool) {
		p.get()
		p.get()
		start := time.Now()
		first := ask(p, bg)
		time.Sleep(50 * time.Millisecond)
		second := ask(p, bg)
		if e := <-first; e.err != ErrOverloaded || e.after != 100*time.Millisecond {
			t.Errorf("first: %+v, want refused after 100 ms", e)
		}
		time.Sleep(10 * time.Millisecond) // the line is not empty for 110 ms
		if e := <-ask(p, bg); e.err != ErrOverloaded || e.after != 5*time.Millisecond {
			t.Errorf("third: %+v, want refused after 5 ms", e)
		}
		if e := <-second; e.err != ErrOverloaded || time.Since(start) != 150*time.Millisecond {
			t.Errorf("second: %+v", e)
		}
		if e := <-ask(p, bg); e.after != 100*time.Millisecond {
			t.Errorf("after an empty line: %+v, want refused after 100 ms", e)
		}
		if _, st := p.Status(); st.Refused != 4 || st.Waiting != 0 {
			t.Errorf("stats %+v, want 4 refused", st)
		}
	})
	run("the client leaves the line", func(t *testing.T, p *Pool) {
		a := p.get()
		p.get()
		ctx, cancel := context.WithCancel(bg)
		gone, next := ask(p, ctx), ask(p, bg)
		cancel()
		if e := <-gone; e.err != context.Canceled {
			t.Errorf("%+v", e)
		}
		a.Release()
		if e := <-next; e.err != nil {
			t.Errorf("the place of the client that left was not free: %+v", e)
		}
		if _, st := p.Status(); st.Refused != 0 {
			t.Error("a client that left was not refused")
		}
	})
	run("uploads", func(t *testing.T, p *Pool) {
		a := p.get()
		b := p.get()
		a.SlowUpload() // the slot is free
		c := p.get()
		if c.Backend != a.Backend {
			t.Error("want the backend with the slow upload")
		}
		a.Uploaded() // over the limit: a and c
		a.SlowUpload()
		wait := ask(p, bg)
		c.Release()
		synctest.Wait()
		if _, st := p.Status(); st.Waiting != 1 {
			t.Error("the finished upload must hold a slot")
		}
		b.Answered(0, false)
		b.Uploaded() // the end of the body after the answer
		if e := <-wait; e.err != nil || e.lease.Backend != b.Backend {
			t.Errorf("%+v", e)
		}
	})
	run("a backend that is down is not a free one", func(t *testing.T, p *Pool) {
		p.get()
		b := p.get()
		for range 5 {
			p.on(b.Backend).Failed(0, errors.New("x"))
		}
		b.Release()
		wait := ask(p, bg)
		if _, st := p.Status(); st.Waiting != 1 {
			t.Fatal("the request did not wait for the backend that is up")
		}
		time.Sleep(time.Millisecond)
		p.checked(b.Backend, Check{UpAfter: 1}, nil)
		if e := <-wait; e.err != nil || e.lease.Backend != b.Backend || e.after != time.Millisecond {
			t.Errorf("a backend came up: %+v", e)
		}
	})
	run("all go down", func(t *testing.T, p *Pool) {
		p.setDown("b")
		a := p.get()
		wait := ask(p, bg)
		for range 5 {
			p.on(a.Backend).Failed(0, errors.New("x"))
		}
		if e := <-wait; e.err != nil || e.lease.Backend == a.Backend || e.after != 0 {
			t.Errorf("no backend is up, so b must serve: %+v", e)
		}
	})
	run("new settings", func(t *testing.T, p *Pool) {
		p.get()
		p.get()
		wait := ask(p, bg)
		p.Update(Settings{MaxInflight: 1, Backends: urls("a", "b", "c")})
		if e := <-wait; e.err != nil || e.lease.Backend.URL.Host != "c" {
			t.Errorf("%+v", e)
		}
		wait = ask(p, bg)
		p.Update(Settings{Backends: urls("a", "b", "c")})
		if e := <-wait; e.err != nil || e.lease.Limited {
			t.Errorf("no limit: %+v", e)
		}
	})
	run("retries wait for a backend they did not try", func(t *testing.T, p *Pool) {
		a, b := p.get(), p.get()
		retry := ask(p, bg, a.Backend)
		normal := ask(p, bg)
		a.Answered(0, false)
		if e := <-normal; e.err != nil || e.lease.Backend != a.Backend {
			t.Errorf("normal: %+v", e)
		}
		b.Answered(0, false)
		if e := <-retry; e.err != nil || e.lease.Backend != b.Backend {
			t.Errorf("retry: %+v", e)
		}
	})
	run("many", func(t *testing.T, p *Pool) {
		var order []string
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * time.Microsecond)
				l, err := p.Pick(bg)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				order = append(order, fmt.Sprint(i))
				mu.Unlock()
				time.Sleep(time.Millisecond)
				l.Release()
			})
		}
		wg.Wait()
		if got := strings.Join(order, " "); got != "0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19" {
			t.Errorf("order %s", got)
		}
	})
}

// The body can end after the attempt: the transport still reads it when the
// backend has answered or the client has gone away. That must take no slot.
func TestLateEndOfTheBody(t *testing.T) {
	for name, end := range map[string]func(*Lease){
		"answered": func(l *Lease) { l.Answered(-1, false) },
		"released": func(l *Lease) { l.Release() },
	} {
		p := NewPool(Settings{Backends: urls("a"), MaxInflight: 1})
		l, err := p.Pick(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		l.SlowUpload()
		end(l)
		l.Uploaded()
		if b, _ := p.Status(); b[0].Busy != 0 {
			t.Errorf("%s, then the end of the body: %d slots in use", name, b[0].Busy)
		}
		l.Release()
	}
}

// Many requests fail at the same time and wait for a slot at another backend.
// They must not take more tokens than there are.
func TestWaitingRetriesDoNotOverdraw(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPool(Settings{Backends: urls("a", "b"), MaxInflight: 1})
		p.tokens = 3
		var held []*Lease
		for range 2 {
			l, _ := p.Pick(t.Context())
			held = append(held, l)
		}
		before := p.tokens
		var got atomic.Int64
		for range 20 {
			go func() {
				if l, err := p.Retry(t.Context(), []*Backend{held[0].Backend}); err == nil {
					got.Add(1)
					l.Release()
				}
			}()
		}
		synctest.Wait()
		held[1].Release()
		synctest.Wait()
		time.Sleep(time.Second)
		if n := got.Load(); n != 3 || p.tokens < 0 {
			t.Errorf("%d repeats with %.1f tokens, %.1f tokens left", n, before, p.tokens)
		}
		// A retry that gets no backend costs nothing.
		p.tokens = 1
		other, _ := p.Pick(t.Context())
		if _, err := p.Retry(t.Context(), []*Backend{held[0].Backend}); err == nil || p.tokens < 1 {
			t.Errorf("error %v, %.1f tokens left, want 1 or more", err, p.tokens)
		}
		other.Release()
		held[0].Release()
	})
}
