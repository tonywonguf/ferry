// Package loadgen is the load generator of the ferry benchmark and e2e tests.
// It runs a fixed number of workers for a fixed time and records the latency
// of every request.
//
// Closed loop (Rate 0): each worker sends its next request when the previous
// one ends. This measures the maximum throughput at that concurrency.
//
// Open loop (Rate > 0): requests are due on a fixed schedule, spread over the
// workers. Latency is measured from the time a request was due, not from the
// time it was sent, so a stall shows up in the tail instead of hiding it
// (no coordinated omission).
package loadgen

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Config describes one run.
type Config struct {
	URL         string
	Concurrency int
	Duration    time.Duration // measured time
	Warmup      time.Duration // requests that start before this are not recorded
	// Proto is "http1" (keep-alive, one connection per worker) or "h2c"
	// (HTTP/2 with prior knowledge over one shared connection).
	Proto string
	// GRPC sends a gRPC-shaped request: POST, content-type application/grpc,
	// a 5-byte length-prefixed message, and it needs trailer grpc-status 0.
	GRPC    bool
	Header  http.Header
	Rate    float64 // total requests per second; 0 means closed loop
	Timeout time.Duration
	// Check, when set, is called for each 2xx response; an error counts as a failure.
	Check func(resp *http.Response, body []byte) error
}

// Result holds the numbers of one run. Latencies are in microseconds.
type Result struct {
	URL          string        `json:"url"`
	Proto        string        `json:"proto"`
	GRPC         bool          `json:"grpc"`
	Concurrency  int           `json:"concurrency"`
	DurationSec  float64       `json:"duration_sec"`
	Rate         float64       `json:"rate"`
	Requests     int64         `json:"requests"`
	Errors       int64         `json:"errors"`
	Codes        map[int]int64 `json:"codes"`
	ErrorSamples []string      `json:"error_samples,omitempty"`
	RPS          float64       `json:"rps"`
	P50          float64       `json:"p50_us"`
	P90          float64       `json:"p90_us"`
	P99          float64       `json:"p99_us"`
	P999         float64       `json:"p999_us"`
	Max          float64       `json:"max_us"`
	Mean         float64       `json:"mean_us"`
	// Latencies holds every recorded latency when Run is asked to keep them.
	Latencies []time.Duration `json:"-"`
}

// Frame wraps msg in the 5-byte gRPC message prefix (not compressed).
func Frame(msg []byte) []byte {
	b := make([]byte, 5+len(msg))
	binary.BigEndian.PutUint32(b[1:5], uint32(len(msg)))
	copy(b[5:], msg)
	return b
}

// NewClient returns the HTTP client for a protocol.
func NewClient(proto string, conns int, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		MaxIdleConns:        conns,
		MaxIdleConnsPerHost: conns,
		DisableCompression:  true,
		IdleConnTimeout:     90 * time.Second,
	}
	var p http.Protocols
	switch proto {
	case "", "http1":
		p.SetHTTP1(true)
	case "h2c":
		p.SetUnencryptedHTTP2(true)
	default:
		return nil, fmt.Errorf("loadgen: unknown proto %q", proto)
	}
	tr.Protocols = &p
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

type worker struct {
	lat     []time.Duration
	codes   map[int]int64
	errs    int64
	samples []string
}

func (w *worker) fail(msg string) {
	w.errs++
	if len(w.samples) < 5 {
		w.samples = append(w.samples, msg)
	}
}

// Run executes the run and returns its result. ctx ends it early.
func Run(ctx context.Context, c Config) (*Result, error) {
	if c.Concurrency < 1 {
		return nil, fmt.Errorf("loadgen: concurrency must be >= 1")
	}
	if c.Duration <= 0 {
		return nil, fmt.Errorf("loadgen: duration must be > 0")
	}
	if c.Rate < 0 {
		return nil, fmt.Errorf("loadgen: rate must be >= 0")
	}
	if c.Timeout == 0 {
		c.Timeout = 10 * time.Second
	}
	client, err := NewClient(c.Proto, c.Concurrency, c.Timeout)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	payload := Frame([]byte("ping"))

	start := time.Now()
	measureFrom := start.Add(c.Warmup)
	end := measureFrom.Add(c.Duration)
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()

	ws := make([]*worker, c.Concurrency)
	var wg sync.WaitGroup
	for i := range ws {
		w := &worker{codes: map[int]int64{}}
		ws[i] = w
		wg.Add(1)
		go func() {
			defer wg.Done()
			var interval time.Duration
			due := start
			if c.Rate > 0 {
				interval = time.Duration(float64(c.Concurrency) / c.Rate * float64(time.Second))
				due = start.Add(time.Duration(i) * interval / time.Duration(c.Concurrency))
			}
			for {
				if c.Rate > 0 {
					if !due.Before(end) {
						return
					}
					if d := time.Until(due); d > 0 {
						t := time.NewTimer(d)
						select {
						case <-ctx.Done():
							t.Stop()
							return
						case <-t.C:
						}
					}
				}
				if ctx.Err() != nil {
					return
				}
				sent := time.Now()
				if c.Rate == 0 {
					due = sent
				}
				code, err := do(ctx, client, c, payload)
				done := time.Now()
				if ctx.Err() != nil && done.After(end) {
					return // cut off by the end of the run: not a failure
				}
				if !due.Before(measureFrom) {
					if code != 0 {
						w.codes[code]++
					}
					if err != nil {
						w.fail(err.Error())
					} else {
						w.lat = append(w.lat, done.Sub(due))
					}
				}
				if c.Rate > 0 {
					due = due.Add(interval)
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil && err != context.DeadlineExceeded {
		return nil, err
	}
	measured := time.Since(measureFrom)
	if measured > c.Duration {
		measured = c.Duration
	}
	r := &Result{URL: c.URL, Proto: c.Proto, GRPC: c.GRPC, Concurrency: c.Concurrency,
		DurationSec: measured.Seconds(), Rate: c.Rate, Codes: map[int]int64{}}
	var all []time.Duration
	for _, w := range ws {
		all = append(all, w.lat...)
		r.Errors += w.errs
		for k, v := range w.codes {
			r.Codes[k] += v
		}
		for _, s := range w.samples {
			if len(r.ErrorSamples) < 5 {
				r.ErrorSamples = append(r.ErrorSamples, s)
			}
		}
	}
	Summarize(r, all)
	return r, nil
}

func do(ctx context.Context, client *http.Client, c Config, payload []byte) (int, error) {
	method, body := http.MethodGet, io.Reader(nil)
	if c.GRPC {
		method, body = http.MethodPost, bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL, body)
	if err != nil {
		return 0, err
	}
	for k, vs := range c.Header {
		req.Header[k] = vs
	}
	if c.GRPC {
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("TE", "trailers")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("status %d", resp.StatusCode)
	}
	if c.GRPC {
		if gs := resp.Trailer.Get("Grpc-Status"); gs != "0" {
			return resp.StatusCode, fmt.Errorf("grpc-status %q", gs)
		}
		if !bytes.Equal(b, payload) {
			return resp.StatusCode, fmt.Errorf("grpc echo mismatch")
		}
	}
	if c.Check != nil {
		if err := c.Check(resp, b); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// Summarize fills the count, rate and latency fields of r from lat. It keeps lat in r.
func Summarize(r *Result, lat []time.Duration) {
	slices.Sort(lat)
	r.Latencies = lat
	r.Requests = int64(len(lat))
	if r.DurationSec > 0 {
		r.RPS = float64(len(lat)) / r.DurationSec
	}
	if len(lat) == 0 {
		return
	}
	us := func(d time.Duration) float64 { return float64(d) / float64(time.Microsecond) }
	r.P50 = us(Percentile(lat, 0.50))
	r.P90 = us(Percentile(lat, 0.90))
	r.P99 = us(Percentile(lat, 0.99))
	r.P999 = us(Percentile(lat, 0.999))
	r.Max = us(lat[len(lat)-1])
	var sum time.Duration
	for _, d := range lat {
		sum += d
	}
	r.Mean = us(sum / time.Duration(len(lat)))
}

// Percentile returns the nearest-rank q-quantile of sorted (0 < q <= 1).
func Percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}
