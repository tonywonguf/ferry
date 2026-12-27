package openloop

import (
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseAnswer(t *testing.T) {
	for _, c := range []struct {
		name, in string
		code     int
		done, ok bool
	}{
		{"complete", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi", 200, true, true},
		{"lower case name", "HTTP/1.1 503 X\r\ncontent-length:0\r\n\r\n", 503, true, true},
		{"body still open", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nh", 200, false, true},
		{"header still open", "HTTP/1.1 200 OK\r\nContent-Le", 0, false, true},
		{"no length", "HTTP/1.1 200 OK\r\nServer: x\r\n\r\n", 0, false, false},
		{"bad length", "HTTP/1.1 200 OK\r\nContent-Length: x\r\n\r\n", 0, false, false},
		{"not HTTP", "SSH-2.0-OpenSSH_10\r\n\r\n", 0, false, false},
		{"short", "HTTP/1.1\r\n\r\n", 0, false, false},
		{"bad code", "HTTP/1.1 2x0 OK\r\n\r\n", 0, false, false},
		{"endless header", strings.Repeat("a", 32<<10), 0, false, false},
	} {
		code, done, err := parseAnswer([]byte(c.in))
		if done != c.done || (err == nil) != c.ok || c.ok && done && code != c.code {
			t.Errorf("%s: got %d %v %v", c.name, code, done, err)
		}
	}
}

func TestQuantile(t *testing.T) {
	var ds []time.Duration
	for i := 1; i <= 1000; i++ {
		ds = append(ds, time.Duration(i)*time.Microsecond)
	}
	for q, want := range map[float64]float64{0.5: 500, 0.99: 990, 0.999: 999, 1: 1000, 0: 1} {
		if got := quantile(ds, q); got != want {
			t.Errorf("quantile %v = %v, want %v", q, got, want)
		}
	}
	if quantile(nil, 0.5) != 0 {
		t.Error("empty sample must give 0")
	}
}

// The mean of the gaps is 1/rate, and they vary like a Poisson process: the
// standard deviation is as large as the mean.
func TestGapsArePoisson(t *testing.T) {
	g := gaps(1000, 7, 1)
	n, sum, sq := 200000, 0.0, 0.0
	for range n {
		x := g().Seconds() * 1000
		sum += x
		sq += x * x
	}
	mean := sum / float64(n)
	sd := math.Sqrt(sq/float64(n) - mean*mean)
	if math.Abs(mean-1) > 0.02 || math.Abs(sd-1) > 0.03 {
		t.Errorf("mean %.3f ms, sd %.3f ms, want 1 and 1", mean, sd)
	}
}

func TestSummarizeCountsGoodAnswers(t *testing.T) {
	a := &tally{all: 5, due: 4, errors: 1, codes: map[int]int64{}}
	a.done(200, 5*time.Millisecond, true)
	a.done(200, 10*time.Millisecond, true)  // on the limit: still good
	a.done(204, 11*time.Millisecond, false) // late: a latency, but no throughput
	a.done(503, time.Microsecond, true)     // not a 2xx: no latency
	r := summarize(Config{Duration: time.Second, SLO: 10 * time.Millisecond}, []*tally{a})
	if r.OK != 3 || r.Good != 2 || r.Errors != 1 || r.Codes[503] != 1 || r.P50 != 10000 || r.All != 5 || r.RPS != 2 {
		t.Errorf("got %+v", r)
	}
}

func h1(addr string) Config {
	return Config{Addr: strings.TrimPrefix(addr, "http://"), Path: "/", Proto: "h1", Conns: 8, Threads: 2,
		Rate: 500, Warmup: 100 * time.Millisecond, Duration: time.Second, Grace: 2 * time.Second, SLO: 100 * time.Millisecond, Seed: 3}
}

func TestRunH1OpenLoop(t *testing.T) {
	var hits, posts atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method == "POST" && r.ContentLength == 3 && r.Header.Get("X-A") == "b" {
			posts.Add(1)
		}
		w.Write([]byte("ok"))
	}))
	defer s.Close()
	c := h1(s.URL)
	c.Body, c.Header = "abc", [][2]string{{"X-A", "b"}}
	r, err := RunH1(c)
	if err != nil {
		t.Fatal(err)
	}
	if r.Due < 400 || r.Due > 600 || r.OK != r.Due || r.Errors+r.Unfinished != 0 {
		t.Errorf("due %d ok %d errors %d unfinished %d, want about 500 and all ok", r.Due, r.OK, r.Errors, r.Unfinished)
	}
	if hits.Load() != r.All || posts.Load() != r.All {
		t.Errorf("server saw %d requests, %d as sent; generator says %d", hits.Load(), posts.Load(), r.All)
	}
}

// A server that stops for 300 ms must show in the latency of every request
// that was due in that time, although the generator could not send them.
func TestStallIsNotHidden(t *testing.T) {
	var n atomic.Int64
	gate := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 300 {
			go func() { time.Sleep(300 * time.Millisecond); close(gate) }()
		}
		if n.Load() >= 300 {
			<-gate
		}
		w.Write([]byte("ok"))
	}))
	defer s.Close()
	r, err := RunH1(h1(s.URL))
	if err != nil {
		t.Fatal(err)
	}
	// 300 of 1,000 ms: a closed loop would show 8 slow requests of 500.
	if r.P90 < 100_000 || r.OK != r.Due {
		t.Errorf("p90 %.0f µs, ok %d of %d: the stall is hidden", r.P90, r.OK, r.Due)
	}
}

func TestRunH1CountsBrokenAndUnfinished(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { // closes each connection after the first bytes
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { c.Read(make([]byte, 1)); c.Close() }()
		}
	}()
	c := h1(ln.Addr().String())
	r, err := RunH1(c)
	if err != nil {
		t.Fatal(err)
	}
	if r.OK != 0 || r.Errors != r.Due || r.Due == 0 {
		t.Errorf("broken server: %+v", r)
	}

	block := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer s.Close()
	defer close(block)
	c = h1(s.URL)
	c.Duration, c.Grace = 200*time.Millisecond, 100*time.Millisecond
	if r, err = RunH1(c); err != nil {
		t.Fatal(err)
	}
	if r.Unfinished != r.Due || r.Due == 0 {
		t.Errorf("silent server: due %d unfinished %d", r.Due, r.Unfinished)
	}
}

func TestClosedLoop(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.Write([]byte("ok"))
	}))
	defer s.Close()
	c := h1(s.URL)
	c.Rate = 0
	r, err := RunH1(c)
	if err != nil {
		t.Fatal(err)
	}
	// 8 connections, 10 ms each: at most 800 per second.
	if r.RPS < 300 || r.RPS > 810 || r.OK != r.Due {
		t.Errorf("%.0f per second, ok %d of %d", r.RPS, r.OK, r.Due)
	}
}

func TestRunH2(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/grpc" {
			w.Write([]byte("ok"))
			return
		}
		w.Header().Set("Trailer", "Grpc-Status")
		w.Write(frame)
		w.Header().Set("Grpc-Status", r.URL.Query().Get("s"))
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	c := h1(strings.TrimPrefix(s.URL, "https://"))
	c.Proto, c.Conns = "h2", 2
	for _, x := range []struct {
		grpc       bool
		path       string
		rate       float64
		ok, errors bool
	}{
		{false, "/", 300, true, false}, {false, "/", 0, true, false},
		{true, "/?s=0", 300, true, false}, {true, "/?s=2", 300, false, true}, {true, "/?s=14", 300, false, false},
	} {
		c.GRPC, c.Path, c.Rate = x.grpc, x.path, x.rate
		c.Duration = 300 * time.Millisecond
		if x.errors { // the first call of each connection checks the server
			if _, err := RunH2(c); err == nil {
				t.Errorf("%+v: a server with bad answers must be an error at the start", x)
			}
			continue
		}
		r, err := RunH2(c)
		if err != nil {
			t.Fatal(err)
		}
		if r.Due == 0 || (r.OK == r.Due) != x.ok || r.Errors+r.Unfinished != 0 {
			t.Errorf("%+v: %+v", x, r)
		}
	}
}
