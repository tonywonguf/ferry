package balance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

func mkPool(strategy string, n int) *Pool {
	var bs []*Backend
	for i := 0; i < n; i++ {
		u, _ := url.Parse("http://b" + string(rune('0'+i)) + ":80")
		bs = append(bs, NewBackend(u))
	}
	return NewPool(strategy, bs)
}

func host(b *Backend) string { return b.URL.Host }

func TestRoundRobin(t *testing.T) {
	p := mkPool(config.RoundRobin, 3)
	var got []string
	for i := 0; i < 6; i++ {
		b, rel, ok := p.Pick()
		if !ok {
			t.Fatal("no backend")
		}
		rel()
		got = append(got, host(b))
	}
	want := []string{"b0:80", "b1:80", "b2:80", "b0:80", "b1:80", "b2:80"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestRoundRobinSkipsDown(t *testing.T) {
	p := mkPool("", 3)
	p.backends[1].SetHealthy(false)
	counts := map[string]int{}
	for i := 0; i < 10; i++ {
		b, rel, ok := p.Pick()
		if !ok {
			t.Fatal("no backend")
		}
		rel()
		counts[host(b)]++
	}
	if counts["b1:80"] != 0 || counts["b0:80"] == 0 || counts["b2:80"] == 0 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestAllDown(t *testing.T) {
	for _, s := range []string{config.RoundRobin, config.LeastRequests} {
		p := mkPool(s, 2)
		for _, b := range p.backends {
			b.SetHealthy(false)
		}
		if b, rel, ok := p.Pick(); ok || b != nil || rel != nil {
			t.Errorf("%s: pick with all down = %v %v %v", s, b, rel != nil, ok)
		}
	}
	if _, _, ok := NewPool("", nil).Pick(); ok {
		t.Error("empty pool picked")
	}
}

func TestLeastRequests(t *testing.T) {
	p := mkPool(config.LeastRequests, 3)
	b0, r0, _ := p.Pick()
	b1, r1, _ := p.Pick()
	b2, r2, _ := p.Pick()
	if b0 == b1 || b1 == b2 || b0 == b2 {
		t.Fatalf("expected three distinct backends, got %s %s %s", host(b0), host(b1), host(b2))
	}
	r1()
	b, r, _ := p.Pick() // the only idle one
	if b != b1 {
		t.Fatalf("picked %s, want %s", host(b), host(b1))
	}
	r()
	r0()
	r2()
	for _, bk := range p.backends {
		if bk.Inflight() != 0 {
			t.Fatalf("inflight leak on %s: %d", host(bk), bk.Inflight())
		}
	}
	// skips unhealthy even when idle
	b1.SetHealthy(false)
	b0.SetHealthy(false)
	if b, rel, _ := p.Pick(); b != b2 {
		t.Fatalf("picked %s, want b2", host(b))
	} else {
		rel()
	}
}

func TestReleaseIdempotent(t *testing.T) {
	p := mkPool("", 1)
	b, rel, _ := p.Pick()
	if b.Inflight() != 1 {
		t.Fatal("want 1")
	}
	rel()
	rel()
	if b.Inflight() != 0 {
		t.Fatalf("inflight = %d", b.Inflight())
	}
}

func TestConcurrentPick(t *testing.T) {
	p := mkPool(config.LeastRequests, 4)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rel, ok := p.Pick()
			if ok {
				rel()
			}
		}()
	}
	wg.Wait()
	for _, b := range p.backends {
		if b.Inflight() != 0 {
			t.Fatal("leak")
		}
	}
}

// scripted probe: results per backend host, consumed in order.
type script struct {
	mu  sync.Mutex
	res map[string][]bool
}

func (s *script) probe(_ context.Context, b *Backend) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.res[host(b)]
	if len(r) == 0 {
		return nil
	}
	s.res[host(b)] = r[1:]
	if r[0] {
		return nil
	}
	return errors.New("down")
}

func TestCheckerThresholds(t *testing.T) {
	p := mkPool("", 2)
	s := &script{res: map[string][]bool{
		// b0: F F T F F F T T  -> a success resets the failure streak
		"b0:80": {false, false, true, false, false, false, true, true},
	}}
	c := NewChecker(p, s.probe, 3, 2, 0)
	b0 := p.backends[0]
	steps := []bool{true, true, true, true, true, false, false, true} // healthy after each round
	for i, want := range steps {
		c.Check(context.Background())
		if b0.Healthy() != want {
			t.Fatalf("round %d: healthy=%v want %v", i, b0.Healthy(), want)
		}
	}
	if !p.backends[1].Healthy() {
		t.Fatal("b1 should stay healthy")
	}
}

func TestCheckerClamps(t *testing.T) {
	p := mkPool("", 1)
	s := &script{res: map[string][]bool{"b0:80": {false, true}}}
	c := NewChecker(p, s.probe, 0, 0, 0)
	c.Check(context.Background())
	if p.backends[0].Healthy() {
		t.Fatal("one failure should mark down when threshold clamps to 1")
	}
	c.Check(context.Background())
	if !p.backends[0].Healthy() {
		t.Fatal("one success should mark up")
	}
}

func TestCheckerTimeoutAndRun(t *testing.T) {
	p := mkPool("", 1)
	slow := func(ctx context.Context, b *Backend) error {
		<-ctx.Done()
		return ctx.Err()
	}
	c := NewChecker(p, slow, 1, 1, 10*time.Millisecond)
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx, ticks); close(done) }()
	ticks <- time.Time{}
	ticks <- time.Time{} // second send returns only after the first Check finished
	cancel()
	<-done
	if p.backends[0].Healthy() {
		t.Fatal("timeout should count as failure")
	}
}

func TestHTTPProbe(t *testing.T) {
	status := http.StatusOK
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/healthz" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/ignored?x=1")
	b := NewBackend(u)
	probe := HTTPProbe(srv.Client(), "/healthz")
	if err := probe(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	status = 503
	mu.Unlock()
	if err := probe(context.Background(), b); err == nil {
		t.Fatal("503 must fail")
	}
	if err := HTTPProbe(srv.Client(), "/other")(context.Background(), b); err == nil {
		t.Fatal("404 must fail")
	}
	srv.Close()
	if err := probe(context.Background(), b); err == nil {
		t.Fatal("closed server must fail")
	}
}

// Concurrent picks must always find the one healthy backend. A version that
// advanced the shared counter on every scan step could skip it under
// contention and report no healthy backend.
func TestPickConcurrentFindsHealthy(t *testing.T) {
	for _, strategy := range []string{config.RoundRobin, config.LeastRequests} {
		p := mkPool(strategy, 2)
		p.Backends()[1].SetHealthy(false)
		var wg sync.WaitGroup
		var mu sync.Mutex
		misses := 0
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 20000; i++ {
					b, rel, ok := p.Pick()
					if !ok || b != p.Backends()[0] {
						mu.Lock()
						misses++
						mu.Unlock()
						continue
					}
					rel()
				}
			}()
		}
		wg.Wait()
		if misses != 0 {
			t.Errorf("%s: %d picks missed the healthy backend", strategy, misses)
		}
	}
}

func TestCheckerOnChange(t *testing.T) {
	p := mkPool(config.RoundRobin, 1)
	b := p.Backends()[0]
	fail := errors.New("down")
	var cur error = fail
	c := NewChecker(p, func(context.Context, *Backend) error { return cur }, 2, 1, 0)
	type ev struct {
		up  bool
		err error
	}
	var evs []ev
	c.OnChange = func(got *Backend, up bool, err error) {
		if got != b {
			t.Errorf("OnChange backend = %v", got.URL)
		}
		evs = append(evs, ev{up, err})
	}
	ctx := context.Background()
	c.Check(ctx) // 1 failure: still up, no event
	if len(evs) != 0 {
		t.Fatalf("event after one failure: %v", evs)
	}
	c.Check(ctx) // 2 failures: down
	c.Check(ctx) // still down: no second event
	cur = nil
	c.Check(ctx) // up after 1 success
	if len(evs) != 2 || evs[0].up || evs[0].err != fail || !evs[1].up || evs[1].err != nil {
		t.Fatalf("events = %+v, want down(err) then up(nil)", evs)
	}
}
