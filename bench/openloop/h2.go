package openloop

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// maxInflight bounds the open requests of the HTTP/2 engine. Requests over
// the bound count as unfinished: the server was hopelessly behind.
const maxInflight = 20000

// closedStreams is the number of open requests per connection in closed loop.
const closedStreams = 8

var frame = []byte{0, 0, 0, 0, 4, 'p', 'i', 'n', 'g'} // one gRPC message

// RunH2 sends requests over HTTP/2, spread over Conns connections.
func RunH2(c Config) (*Result, error) {
	clients := make([]*http.Client, c.Conns)
	for i := range clients {
		tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableCompression: true}
		var p http.Protocols
		if c.Proto == "h2" {
			p.SetHTTP2(true)
		} else {
			p.SetUnencryptedHTTP2(true)
		}
		tr.Protocols = &p
		clients[i] = &http.Client{Transport: tr}
		defer tr.CloseIdleConnections()
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.Warmup+c.Duration+c.Grace+time.Second)
	defer cancel()
	for _, cl := range clients { // open every connection before the clock starts
		if _, err := c.call(ctx, cl); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	if c.Rate == 0 {
		return c.closedH2(ctx, clients, start), nil
	}

	t := &tally{codes: map[int]int64{}}
	var mu sync.Mutex
	var inflight, open atomic.Int64 // open: only requests that count
	end := c.Warmup + c.Duration
	gap := gaps(c.Rate, c.Seed, 0)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	i, sent := 0, int64(0)
	for next := gap(); next < end; next += gap() {
		for time.Since(start) < next {
		}
		counted := next >= c.Warmup
		if inflight.Load() >= maxInflight {
			if counted {
				mu.Lock()
				t.due++
				t.unfinished++
				mu.Unlock()
			}
			continue
		}
		inflight.Add(1)
		sent++
		if counted {
			open.Add(1)
		}
		cl := clients[i%len(clients)]
		i++
		go func() {
			defer inflight.Add(-1)
			late := time.Since(start) - next
			code, err := c.call(ctx, cl)
			lat := time.Since(start) - next
			if !counted {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			open.Add(-1)
			t.due++
			t.late = append(t.late, late)
			if err != nil {
				t.errors++
				return
			}
			t.done(code, lat, next+lat <= end)
		}()
	}
	for time.Since(start) < end+c.Grace && inflight.Load() > 0 {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.due += open.Load()
	t.unfinished += open.Load()
	t.all = sent
	return summarize(c, []*tally{t}), nil
}

func (c Config) closedH2(ctx context.Context, clients []*http.Client, start time.Time) *Result {
	var wg sync.WaitGroup
	var ts []*tally
	end := c.Warmup + c.Duration
	for _, cl := range clients {
		for range closedStreams {
			t := &tally{codes: map[int]int64{}}
			ts = append(ts, t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					sent := time.Since(start)
					if sent >= end {
						return
					}
					code, err := c.call(ctx, cl)
					t.all++
					now := time.Since(start)
					if sent < c.Warmup || now > end {
						continue
					}
					t.due++
					if err != nil {
						t.errors++
						continue
					}
					t.done(code, now-sent, true)
				}
			}()
		}
	}
	wg.Wait()
	return summarize(c, ts)
}

// call does one request and checks the answer.
func (c Config) call(ctx context.Context, cl *http.Client) (int, error) {
	scheme := "http://"
	if c.Proto == "h2" {
		scheme = "https://"
	}
	method, body := http.MethodGet, io.Reader(nil)
	if c.GRPC {
		method, body = http.MethodPost, bytes.NewReader(frame)
	}
	req, err := http.NewRequestWithContext(ctx, method, scheme+c.Addr+c.Path, body)
	if err != nil {
		return 0, err
	}
	for _, h := range c.Header {
		req.Header.Set(h[0], h[1])
	}
	if c.GRPC {
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("TE", "trailers")
	}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if c.GRPC && resp.StatusCode == 200 {
		gs := resp.Trailer.Get("Grpc-Status")
		if gs == "" {
			gs = resp.Header.Get("Grpc-Status") // an answer with trailers only
		}
		if gs == "14" {
			return http.StatusServiceUnavailable, nil // UNAVAILABLE: refused by the proxy
		}
		if gs != "0" || !bytes.Equal(b, frame) {
			return 0, fmt.Errorf("grpc-status %q, %d body bytes", gs, len(b))
		}
	}
	return resp.StatusCode, nil
}
