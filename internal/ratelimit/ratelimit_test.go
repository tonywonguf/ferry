package ratelimit

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestBurstAndRefill(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(2, 3, c.now) // 2 tokens/s, burst 3
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("k"); !ok {
			t.Fatalf("request %d refused inside burst", i)
		}
	}
	ok, ra := l.Allow("k")
	if ok || ra != 500*time.Millisecond {
		t.Fatalf("ok=%v retryAfter=%v, want refused and 500ms", ok, ra)
	}
	c.advance(250 * time.Millisecond)
	if ok, ra := l.Allow("k"); ok || ra != 250*time.Millisecond {
		t.Fatalf("after 250ms: ok=%v ra=%v", ok, ra)
	}
	c.advance(250 * time.Millisecond) // 0.5 s total = 1 token
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("refill by one token failed")
	}
	if ok, _ := l.Allow("k"); ok {
		t.Fatal("bucket should be empty again")
	}
	c.advance(time.Hour) // refill caps at burst
	n := 0
	for ; n < 10; n++ {
		if ok, _ := l.Allow("k"); !ok {
			break
		}
	}
	if n != 3 {
		t.Fatalf("after long idle allowed %d, want burst 3", n)
	}
}

func TestKeysIndependent(t *testing.T) {
	c := &clock{t: time.Unix(0, 0)}
	l := New(1, 1, c.now)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("a")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("a second should be refused")
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("b must have its own bucket")
	}
}

func TestClockGoesBackwards(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(1, 1, c.now)
	l.Allow("k")
	c.advance(-time.Hour)
	if ok, _ := l.Allow("k"); ok {
		t.Fatal("backwards clock must not grant tokens")
	}
}

func TestDefaultClock(t *testing.T) {
	l := New(1000, 1, nil)
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("first request refused")
	}
}

// A bucket is forgotten only when it is full again, so forgetting it changes
// nothing for the client.
func TestIdleKeysAreForgotten(t *testing.T) {
	c := &clock{t: time.Unix(0, 0)}
	l := New(2, 10, c.now) // full again after 5 s
	for i := range 1000 {
		l.Allow(fmt.Sprint(i))
	}
	for range 10 {
		l.Allow("busy")
	}
	if l.Len() != 1001 {
		t.Fatalf("len = %d, want 1001", l.Len())
	}
	for range 3 { // busy takes 2 tokens each second and stays empty
		c.advance(2500 * time.Millisecond)
		for i := range 6 {
			if ok, _ := l.Allow("busy"); ok != (i < 5) {
				t.Fatalf("request %d of the busy key: ok = %v", i, ok)
			}
		}
	}
	if l.Len() != 1001 { // the idle keys are full now, but still in the old map
		t.Fatalf("len after 7.5 s = %d, want 1001", l.Len())
	}
	c.advance(2500 * time.Millisecond)
	l.Allow("busy")
	if l.Len() != 1 {
		t.Fatalf("len after 10 s = %d, want only the busy key", l.Len())
	}
}

// With a slow refill nothing is full again for hours. The number of keys still
// has a bound, and the newest keys keep their buckets.
func TestKeysAreBounded(t *testing.T) {
	c := &clock{t: time.Unix(0, 0)}
	l := New(0.001, 1, c.now)
	for i := range 3 * maxKeys {
		l.Allow(fmt.Sprint(i))
		if l.Len() > 2*maxKeys {
			t.Fatalf("len = %d after %d keys", l.Len(), i)
		}
	}
	for i := 2 * maxKeys; i < 3*maxKeys; i++ {
		if ok, _ := l.Allow(fmt.Sprint(i)); ok {
			t.Fatalf("key %d lost its bucket", i)
		}
	}
}

// One more key must cost the same with 100,000 busy keys as with 100.
func BenchmarkNewKey(b *testing.B) {
	for _, n := range []int{100, 100_000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			c := &clock{t: time.Unix(0, 0)}
			l := New(0.001, 1, c.now)
			for i := range n {
				l.Allow(fmt.Sprint(i))
			}
			keys := make([]string, b.N)
			for i := range keys {
				keys[i] = fmt.Sprint("new", i)
			}
			b.ResetTimer()
			for _, k := range keys {
				l.Allow(k)
			}
		})
	}
}

func TestConcurrent(t *testing.T) {
	c := &clock{t: time.Unix(0, 0)} // frozen clock: exactly burst allowed
	l := New(1, 100, c.now)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := l.Allow("k"); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 100 {
		t.Fatalf("allowed %d, want 100", allowed.Load())
	}
}
