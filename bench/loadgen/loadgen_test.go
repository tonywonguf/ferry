package loadgen

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	var xs []time.Duration
	for i := 1; i <= 1000; i++ {
		xs = append(xs, time.Duration(i))
	}
	for q, want := range map[float64]time.Duration{0.5: 500, 0.9: 900, 0.99: 990, 0.999: 999, 1: 1000, 0.0001: 1} {
		if got := Percentile(xs, q); got != want {
			t.Errorf("Percentile(%v) = %v, want %v", q, got, want)
		}
	}
	if Percentile(nil, 0.5) != 0 {
		t.Error("empty must give 0")
	}
	if got := Percentile([]time.Duration{5}, 0); got != 5 {
		t.Errorf("q=0 single = %v", got)
	}
	if got := Percentile([]time.Duration{1, 2}, 2); got != 2 {
		t.Errorf("q>1 = %v, want last", got)
	}
	if got := Percentile([]time.Duration{1, 2}, 1.25); got != 2 { // rank lands one past the end
		t.Errorf("q=1.25 = %v, want last", got)
	}
}

func TestSummarize(t *testing.T) {
	r := &Result{DurationSec: 2}
	lat := []time.Duration{4 * time.Microsecond, 1 * time.Microsecond, 3 * time.Microsecond, 2 * time.Microsecond}
	Summarize(r, lat)
	if r.Requests != 4 || r.RPS != 2 || r.P50 != 2 || r.P99 != 4 || r.Max != 4 || r.Mean != 2.5 || r.P90 != 4 || r.P999 != 4 {
		t.Errorf("result = %+v", r)
	}
	if r.Latencies[0] != time.Microsecond {
		t.Error("latencies must be sorted")
	}
	z := &Result{}
	Summarize(z, nil)
	if z.Requests != 0 || z.RPS != 0 || z.P50 != 0 {
		t.Errorf("empty = %+v", z)
	}
}

func TestFrame(t *testing.T) {
	f := Frame([]byte("hi"))
	if len(f) != 7 || f[0] != 0 || f[1] != 0 || f[2] != 0 || f[3] != 0 || f[4] != 2 || string(f[5:]) != "hi" {
		t.Errorf("frame = %v", f)
	}
	big := Frame(make([]byte, 300))
	if big[3] != 1 || big[4] != 44 {
		t.Errorf("length prefix of 300 = %v", big[:5])
	}
}

func TestRunClosedLoop(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.Header.Get("X-Test") != "yes" {
			w.WriteHeader(400)
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	r, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 4, Duration: 300 * time.Millisecond,
		Warmup: 100 * time.Millisecond, Header: http.Header{"X-Test": {"yes"}}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Errors != 0 || r.Requests < 50 || r.Codes[200] != r.Requests {
		t.Fatalf("result = %+v", r)
	}
	if r.Requests >= n.Load() {
		t.Errorf("warmup requests were recorded: recorded %d of %d served", r.Requests, n.Load())
	}
	if r.DurationSec < 0.25 || r.DurationSec > 0.3 || r.RPS <= 0 || r.P50 <= 0 || r.P50 > r.P99 || r.P99 > r.Max {
		t.Errorf("numbers = %+v", r)
	}
	if r.Concurrency != 4 || r.Proto != "" || r.URL != srv.URL {
		t.Errorf("echoed config = %+v", r)
	}
}

func TestRunOpenLoopRate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	r, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 4, Duration: time.Second, Rate: 400})
	if err != nil {
		t.Fatal(err)
	}
	// The count follows the schedule, not the server speed: 400 due
	// requests, evenly staggered over the workers.
	if r.Requests < 396 || r.Requests > 401 || r.Rate != 400 {
		t.Errorf("rate 400 for 1s gave %d requests (%+v)", r.Requests, r)
	}
	// A request is never sent before it is due, so no latency is negative.
	if r.Latencies[0] < 0 {
		t.Errorf("min latency %v: a request was sent before its due time", r.Latencies[0])
	}
}

// In open loop a stalled server shows up as latency measured from the due
// time, not hidden by the late send.
func TestRunOpenLoopCountsStall(t *testing.T) {
	var first atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.CompareAndSwap(false, true) {
			time.Sleep(200 * time.Millisecond)
		}
	}))
	defer srv.Close()
	r, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 500 * time.Millisecond, Rate: 100})
	if err != nil {
		t.Fatal(err)
	}
	// About 20 requests were due during the stall; each waited for it, so
	// the p90 must be well above the normal sub-millisecond latency.
	if r.P90 < 50_000 {
		t.Errorf("p90 = %vus, want the stall (>= 50ms) visible", r.P90)
	}
}

func TestRunErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			http.Error(w, "no", 503)
			return
		}
		io.WriteString(w, "x")
	}))
	defer srv.Close()
	r, err := Run(context.Background(), Config{URL: srv.URL + "/bad", Concurrency: 2, Duration: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if r.Requests != 0 || r.Errors == 0 || r.Codes[503] != r.Errors || len(r.ErrorSamples) == 0 || len(r.ErrorSamples) > 5 {
		t.Errorf("503 run = %+v", r)
	}
	r, _ = Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 50 * time.Millisecond,
		Check: func(*http.Response, []byte) error { return errors.New("wrong body") }})
	if r.Requests != 0 || r.Errors == 0 || r.ErrorSamples[0] != "wrong body" {
		t.Errorf("check run = %+v", r)
	}
	srv.Close()
	r, _ = Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 50 * time.Millisecond})
	if r.Errors == 0 || len(r.Codes) != 0 {
		t.Errorf("closed server run = %+v", r)
	}
}

func TestRunGRPC(t *testing.T) {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	p.SetHTTP1(true)
	mode := atomic.Int64{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/grpc" || r.Header.Get("Te") != "trailers" || r.ProtoMajor != 2 {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Trailer", "Grpc-Status")
		switch mode.Load() {
		case 0:
			w.Write(b)
			w.Header().Set("Grpc-Status", "0")
		case 1:
			w.Write(b)
			w.Header().Set("Grpc-Status", "13")
		case 2:
			w.Write([]byte("other"))
			w.Header().Set("Grpc-Status", "0")
		}
	}))
	srv.Config.Protocols = &p
	srv.Start()
	defer srv.Close()
	cfg := Config{URL: srv.URL, Concurrency: 2, Duration: 100 * time.Millisecond, Proto: "h2c", GRPC: true}
	r, err := Run(context.Background(), cfg)
	if err != nil || r.Errors != 0 || r.Requests == 0 {
		t.Fatalf("grpc ok run = %+v, %v", r, err)
	}
	mode.Store(1)
	if r, _ := Run(context.Background(), cfg); r.Requests != 0 || r.ErrorSamples[0] != `grpc-status "13"` {
		t.Errorf("grpc-status 13 run = %+v", r)
	}
	mode.Store(2)
	if r, _ := Run(context.Background(), cfg); r.Requests != 0 || r.ErrorSamples[0] != "grpc echo mismatch" {
		t.Errorf("echo mismatch run = %+v", r)
	}
}

func TestRunConfigErrors(t *testing.T) {
	bad := []Config{
		{URL: "http://x", Concurrency: 0, Duration: time.Second},
		{URL: "http://x", Concurrency: 1, Duration: 0},
		{URL: "http://x", Concurrency: 1, Duration: time.Second, Rate: -1},
		{URL: "http://x", Concurrency: 1, Duration: time.Second, Proto: "spdy"},
	}
	for i, c := range bad {
		if _, err := Run(context.Background(), c); err == nil {
			t.Errorf("config %d: want error", i)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, Config{URL: "http://127.0.0.1:1", Concurrency: 1, Duration: time.Second}); err == nil {
		t.Error("cancelled context: want error")
	}
}

// An explicit Timeout ends a request that hangs; it counts as an error.
func TestRunTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	r, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 300 * time.Millisecond, Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if r.Errors < 2 || r.Requests != 0 {
		t.Errorf("hanging server with 50ms timeout: %+v", r)
	}
}

// Every 2xx code is a success, 299 included.
func TestRunStatus299(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) }))
	defer srv.Close()
	r, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 50 * time.Millisecond})
	if err != nil || r.Errors != 0 || r.Requests == 0 || r.Codes[299] != r.Requests {
		t.Errorf("299 run = %+v, %v", r, err)
	}
}
