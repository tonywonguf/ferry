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

func TestPrune(t *testing.T) {
	c := &clock{t: time.Unix(0, 0)}
	l := New(1, 1, c.now)
	for i := 0; i < pruneAbove; i++ {
		l.Allow(fmt.Sprint(i))
	}
	if l.Len() != pruneAbove {
		t.Fatalf("len = %d", l.Len())
	}
	c.advance(time.Minute) // all buckets are full again
	l.Allow("new")
	if l.Len() != 1 {
		t.Fatalf("len after prune = %d, want 1", l.Len())
	}
	// busy buckets survive pruning
	l2 := New(1, 1, c.now)
	l2.Allow("busy")
	for i := 0; i < pruneAbove-1; i++ {
		l2.Allow(fmt.Sprint(i))
	}
	l2.Allow("trigger")
	if ok, _ := l2.Allow("busy"); ok {
		t.Fatal("busy key lost its state")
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
