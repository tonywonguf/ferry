package upstream

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tonywonguf/ferry/internal/balance"
	"github.com/tonywonguf/ferry/internal/config"
)

func pool(names ...string) *balance.Pool {
	s := balance.Settings{Check: balance.Check{DownAfter: 1, UpAfter: 1}}
	for _, n := range names {
		s.Backends = append(s.Backends, &url.URL{Scheme: "http", Host: n})
	}
	return balance.NewPool(s)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// send runs one request through a Transport over base.
func send(t *testing.T, p *balance.Pool, base roundTripFunc, req *http.Request) (*http.Response, error) {
	t.Helper()
	req, call := WithCall(req)
	defer call.End()
	return (&Transport{Pool: p, Base: base}).RoundTrip(req)
}

func open(p *balance.Pool) int {
	n := 0
	backends, _ := p.Status()
	for _, b := range backends {
		n += b.Open
	}
	return n
}

var (
	errDial    = &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	errDialDue = &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	errReset   = &net.OpError{Op: "read", Err: errors.New("connection reset")}
	errDue     = &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}
	errInvalid = errors.New("net/http: invalid trailer")
)

// TestRepeatRule goes through each kind of request and each kind of failure.
func TestRepeatRule(t *testing.T) {
	reads := func(b io.Reader) { io.ReadFull(b, make([]byte, 1)) }
	for _, tc := range []struct {
		name     string
		method   string
		body     bool
		upgrade  bool
		err      error
		readBody bool // the backend got a part of the body
		attempts int
	}{
		{"GET, refused", "GET", false, false, errDial, false, 3},
		{"GET, no connection in time", "GET", false, false, errDialDue, false, 3},
		{"GET, broken", "GET", false, false, errReset, false, 3},
		{"GET, end of file", "GET", false, false, io.EOF, false, 3},
		{"GET, too slow", "GET", false, false, errDue, false, 1},
		{"HEAD, broken", "HEAD", false, false, errReset, false, 3},
		{"OPTIONS, broken", "OPTIONS", false, false, errReset, false, 3},
		{"TRACE, broken", "TRACE", false, false, errReset, false, 3},
		{"GET with a body, broken", "GET", true, false, errReset, true, 1},
		{"GET with a body, refused", "GET", true, false, errDial, false, 3},
		{"WebSocket, broken", "GET", false, true, errReset, false, 1},
		{"WebSocket, refused", "GET", false, true, errDial, false, 3},
		{"POST, refused", "POST", true, false, errDial, false, 3},
		{"POST, refused, but the body was read", "POST", true, false, errDial, true, 1},
		{"POST, broken", "POST", true, false, errReset, true, 1},
		{"POST, broken before the body", "POST", true, false, errReset, false, 1},
		{"POST without a body, broken", "POST", false, false, errReset, false, 1},
		{"POST without a body, refused", "POST", false, false, errDial, false, 3},
		{"PUT without a body, broken", "PUT", false, false, errReset, false, 1},
		{"DELETE, broken", "DELETE", false, false, errReset, false, 1},
		{"unknown method, broken", "get", false, false, errReset, false, 1},
		{"GET, but the request is not valid", "GET", false, false, errInvalid, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pool("a", "b", "c", "d")
			var seen []string
			req := httptest.NewRequest("GET", "http://edge/x?y=1", nil)
			req.Method = tc.method
			req.Body = nil
			if tc.body {
				req.Body = io.NopCloser(strings.NewReader("data"))
			}
			if tc.upgrade {
				req.Header.Set("Upgrade", "websocket")
			}
			_, err := send(t, p, func(r *http.Request) (*http.Response, error) {
				seen = append(seen, r.URL.Host)
				if tc.readBody {
					reads(r.Body)
				}
				if r.Body != nil {
					r.Body.Close()
				}
				return nil, tc.err
			}, req)
			if err != tc.err {
				t.Errorf("error %v, want the last one", err)
			}
			if len(seen) != tc.attempts || len(slices.Compact(slices.Sorted(slices.Values(seen)))) != len(seen) {
				t.Errorf("backends %v, want %d different ones", seen, tc.attempts)
			}
			if n := open(p); n != 0 {
				t.Errorf("%d requests still open", n)
			}
		})
	}
}

// With an Idempotency-Key net/http itself sends a request again on a new
// connection. When that dial fails, the first backend may have done the work.
func TestIdempotencyKey(t *testing.T) {
	for _, tc := range []struct {
		method, key string
		attempts    int
	}{{"POST", "Idempotency-Key", 1}, {"POST", "X-Idempotency-Key", 1}, {"GET", "Idempotency-Key", 3}, {"POST", "Other", 3}} {
		n := 0
		req := httptest.NewRequest(tc.method, "http://edge/", nil)
		req.Header.Set(tc.key, "1")
		send(t, pool("a", "b", "c", "d"), func(*http.Request) (*http.Response, error) { n++; return nil, errDial }, req)
		if n != tc.attempts {
			t.Errorf("%s with %s: %d attempts, want %d", tc.method, tc.key, n, tc.attempts)
		}
	}
}

// HTTP/2 returns an error only after the Read of the body has ended. A client
// that waits for the first answer sends nothing more, so Close must end it.
func TestCloseEndsARead(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	p := pool("a", "b")
	req := httptest.NewRequest("POST", "http://edge/", r)
	_, err := send(t, p, func(r *http.Request) (*http.Response, error) {
		done := make(chan bool)
		go func() { io.ReadAll(r.Body); close(done) }()
		time.Sleep(10 * time.Millisecond)
		r.Body.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the read did not end")
		}
		if n, err := r.Body.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Errorf("read after the end: %d bytes, error %v", n, err)
		}
		return nil, errReset
	}, req)
	if err != errReset {
		t.Errorf("error %v: the client is not to blame", err)
	}
}

// The second backend gets the whole request, although the transport closed the
// body after the first attempt.
func TestSecondAttemptIsComplete(t *testing.T) {
	p := pool("a", "b")
	first := true
	req := httptest.NewRequest("POST", "http://edge/x%2Fy?z=1", strings.NewReader("data"))
	req.Host = "edge.example"
	resp, err := send(t, p, func(r *http.Request) (*http.Response, error) {
		if first {
			first = false
			r.Body.Close()
			return nil, errDial
		}
		b, err := io.ReadAll(r.Body)
		if string(b) != "data" || err != nil || r.Host != "edge.example" || r.URL.String() != "http://b/x%2Fy?z=1" {
			t.Errorf("second attempt: %q %v %s %s", b, err, r.Host, r.URL)
		}
		return &http.Response{StatusCode: 500}, nil
	}, req)
	if err != nil || resp.StatusCode != 500 {
		t.Errorf("%v %v, want the answer 500 without another attempt", resp, err)
	}
	if req.URL.Host != "edge" {
		t.Errorf("the request of the caller changed: %s", req.URL)
	}
}

// up reports whether the pool still has its backend up after n equal requests.
func upAfter(t *testing.T, n int, base roundTripFunc, mk func() *http.Request) (bool, error) {
	t.Helper()
	p := pool("a", "b")
	var last error
	for range n {
		_, last = send(t, p, base, mk())
	}
	backends, _ := p.Status()
	return backends[0].Up && backends[1].Up, last
}

func TestWhoIsToBlame(t *testing.T) {
	get := func() *http.Request { return httptest.NewRequest("GET", "http://edge/", nil) }
	broken := func(*http.Request) (*http.Response, error) { return nil, errReset }
	if up, _ := upAfter(t, 10, broken, get); up {
		t.Error("broken connections must mark the backend down")
	}
	if up, _ := upAfter(t, 10, func(*http.Request) (*http.Response, error) { return nil, errDue }, get); up {
		t.Error("timeouts must mark the backend down")
	}
	if up, _ := upAfter(t, 20, func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 503}, nil }, get); !up {
		t.Error("a 503 is an answer")
	}
	if up, err := upAfter(t, 20, func(*http.Request) (*http.Response, error) { return nil, errInvalid }, get); !up || err != errInvalid {
		t.Errorf("up %v, error %v: a request that is not valid is not the fault of the backend", up, err)
	}
	left := func() *http.Request {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return get().WithContext(ctx)
	}
	if up, err := upAfter(t, 20, broken, left); !up || err != errReset {
		t.Errorf("up %v, error %v: a client that left is not the fault of the backend", up, err)
	}
	badBody := func() *http.Request {
		r, w := io.Pipe()
		w.CloseWithError(errors.New("malformed chunked encoding"))
		return httptest.NewRequest("POST", "http://edge/", r)
	}
	readAll := func(r *http.Request) (*http.Response, error) { _, err := io.ReadAll(r.Body); return nil, err }
	if up, err := upAfter(t, 20, readAll, badBody); !up || err != ErrClient {
		t.Errorf("up %v, error %v: a bad body is not the fault of the backend", up, err)
	}
	// The end of a good body is not an error of the client.
	good := func() *http.Request { return httptest.NewRequest("POST", "http://edge/", strings.NewReader("x")) }
	if up, err := upAfter(t, 20, func(r *http.Request) (*http.Response, error) { io.ReadAll(r.Body); return nil, errReset }, good); up || err != errReset {
		t.Errorf("up %v, error %v: the backend broke the connection", up, err)
	}
}

func TestEmptyPool(t *testing.T) {
	if _, err := send(t, pool(), nil, httptest.NewRequest("GET", "http://edge/", nil)); err != balance.ErrNoBackend {
		t.Errorf("error %v", err)
	}
}

// With an empty budget the first failure is final.
func TestNoBudget(t *testing.T) {
	p := pool("a", "b")
	attempts := 0
	for range 1000 {
		send(t, p, func(*http.Request) (*http.Response, error) { attempts++; return nil, errReset }, httptest.NewRequest("GET", "http://edge/", nil))
	}
	if attempts > 1000+200+100 || attempts < 1290 {
		t.Errorf("%d attempts for 1000 requests, want 1300 at most", attempts)
	}
}

// The latency of a backend starts at the end of the request body. The time that
// a client needs for its upload is not the fault of the backend.
func TestLatencyStartsAfterTheBody(t *testing.T) {
	const think, upload = 50 * time.Millisecond, 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/early" {
			http.NewResponseController(w).EnableFullDuplex()
			w.WriteHeader(http.StatusForbidden)
			http.NewResponseController(w).Flush()
		}
		io.Copy(io.Discard, r.Body)
		time.Sleep(think)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	latency := func(strategy, path string, slowBody bool) time.Duration {
		p := balance.NewPool(balance.Settings{Strategy: strategy, Backends: []*url.URL{u}})
		req := httptest.NewRequest("GET", "http://edge"+path, nil)
		if slowBody {
			r, w := io.Pipe()
			go func() {
				io.WriteString(w, "first")
				time.Sleep(upload)
				io.WriteString(w, "last")
				w.Close()
			}()
			req = httptest.NewRequest("POST", "http://edge"+path, r)
		}
		resp, err := send(t, p, http.DefaultTransport.RoundTrip, req)
		if err != nil {
			t.Fatal(err)
		}
		backends, _ := p.Status()
		resp.Body.Close()
		return backends[0].Latency
	}
	for _, slowBody := range []bool{false, true} {
		if d := latency(config.PeakEWMA, "/", slowBody); d < think*9/10 || d > upload {
			t.Errorf("slow body %v: latency %v, want about %v", slowBody, d, think)
		}
	}
	if d := latency(config.PeakEWMA, "/early", true); d != 0 {
		t.Errorf("an answer before the end of the body: latency %v, want no sample", d)
	}
	if d := latency(config.RoundRobin, "/", true); d != 0 {
		t.Errorf("round_robin: latency %v, want no sample", d)
	}
}

// A 5xx makes a backend less attractive, a 4xx does not.
func TestErrorsCountAsSlow(t *testing.T) {
	for code, want := range map[int]bool{200: false, 404: false, 499: false, 500: true, 503: true} {
		p := balance.NewPool(balance.Settings{Strategy: config.PeakEWMA, Backends: []*url.URL{{Scheme: "http", Host: "a"}}})
		first, _ := p.Pick(context.Background())
		first.Answered(time.Second, false)
		first.Release()
		for range 5 { // each error doubles the average, up to 10 s
			send(t, p, func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: code}, nil }, httptest.NewRequest("GET", "http://edge/", nil))
		}
		backends, _ := p.Status()
		if got := backends[0].Latency > 5*time.Second; got != want {
			t.Errorf("status %d: latency %v", code, backends[0].Latency)
		}
	}
}

// A client that sends its body slowly gives the slot back after 100 ms, and
// takes one again when the backend has the whole body.
func TestSlowUploadGivesTheSlotBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := balance.NewPool(balance.Settings{
			Backends:    []*url.URL{{Scheme: "http", Host: "a"}},
			MaxInflight: 1,
		})
		busy := func() int {
			synctest.Wait()
			b, _ := p.Status()
			return b[0].Busy
		}
		answer := make(chan bool)
		base := func(r *http.Request) (*http.Response, error) {
			io.Copy(io.Discard, r.Body)
			<-answer
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
		client, upload := io.Pipe()
		done := make(chan error)
		go func() {
			_, err := send(t, p, base, httptest.NewRequest("POST", "/", client))
			done <- err
		}()
		if n := busy(); n != 1 {
			t.Errorf("%d slots in use at the start, want 1", n)
		}
		time.Sleep(slowUpload - time.Millisecond)
		if n := busy(); n != 1 {
			t.Errorf("%d slots in use before the time, want 1", n)
		}
		time.Sleep(2 * time.Millisecond)
		if n := busy(); n != 0 {
			t.Errorf("%d slots in use by a slow upload, want 0", n)
		}
		upload.Close()
		if n := busy(); n != 1 {
			t.Errorf("%d slots in use when the backend works, want 1", n)
		}
		// Now the backend is full, and the next request waits and gets no place.
		start := time.Now()
		_, err := send(t, p, base, httptest.NewRequest("GET", "/", nil))
		if !errors.Is(err, balance.ErrOverloaded) || time.Since(start) != 100*time.Millisecond {
			t.Errorf("error %v after %v, want ErrOverloaded after 100ms", err, time.Since(start))
		}
		answer <- true
		if err := <-done; err != nil || busy() != 0 {
			t.Errorf("error %v, %d slots in use at the end", err, busy())
		}
	})
}

// Without a sample there is no latency, also when the answer came before the
// end of the body.
func TestNoSampleForAnEarlyAnswer(t *testing.T) {
	p := balance.NewPool(balance.Settings{
		Backends: []*url.URL{{Scheme: "http", Host: "a"}},
		Strategy: "peak_ewma",
	})
	early := func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}
	if _, err := send(t, p, early, httptest.NewRequest("POST", "/", strings.NewReader("body"))); err != nil {
		t.Fatal(err)
	}
	if b, _ := p.Status(); b[0].Latency != 0 {
		t.Errorf("latency %v from an answer without a known start", b[0].Latency)
	}
	if d := took(time.Now(), &clientBody{}); d >= 0 {
		t.Errorf("a body that is not sent gives the latency %v", d)
	}
}
