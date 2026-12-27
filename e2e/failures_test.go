package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/bench/loadgen"
)

// poolCfg is cfgJSON with extra settings for the pool.
func poolCfg(settings, extra string, backends ...string) string {
	return strings.Replace(cfgJSON(extra, backends, oneRoute), `{"p":{`, `{"p":{`+settings, 1)
}

// load sends GET requests at a fixed rate and returns the result.
func load(t *testing.T, f *ferry, rate float64, d time.Duration) func() *loadgen.Result {
	t.Helper()
	type out struct {
		r   *loadgen.Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		r, err := loadgen.Run(context.Background(), loadgen.Config{URL: f.url("/"), Concurrency: 32, Duration: d, Proto: "http1", Rate: rate})
		done <- out{r, err}
	}()
	return func() *loadgen.Result {
		t.Helper()
		o := <-done
		if o.err != nil {
			t.Fatal(o.err)
		}
		return o.r
	}
}

// A backend dies under load, and comes back later. No GET fails. The health
// checks are at their defaults, so they see the problem only after 6 s.
func TestKillLosesNoGET(t *testing.T) {
	a, b, c := startBackend(t, "A", false), startBackend(t, "B", false), startBackend(t, "C", false)
	f := startFerry(t, cfgJSON(`"health":{"path":"/healthz"},`, []string{a.addr, b.addr, c.addr}, oneRoute))
	wait := load(t, f, 2000, 8*time.Second)
	time.Sleep(time.Second)
	b.kill(t)
	f.log.waitCount(t, "is down", 1, 500*time.Millisecond) // from the traffic
	start(t, "backend", nil, "-addr", b.addr, "-name", "B2")
	f.log.waitCount(t, "is up", 1, 6*time.Second)
	r := wait()
	if r.Errors != 0 || r.Requests < 10_000 {
		t.Errorf("%d of %d requests failed: codes %v %q", r.Errors, r.Requests, r.Codes, r.ErrorSamples)
	}
	if code, body, _ := get(t, client(), f.url("/"), nil); code != 200 {
		t.Errorf("status %d %q", code, body)
	}
	t.Logf("%d requests, retries:\n%s", r.Requests, grepLines(f.metrics(t), "ferry_retries"))
}

func grepLines(s, sub string) string {
	var out []string
	for l := range strings.Lines(s) {
		if strings.HasPrefix(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "")
}

// breaker is a backend that reads each request and then breaks the connection
// (mode "break") or never answers (mode "hang"). It counts the request ids.
type breaker struct {
	*httptest.Server
	mu   sync.Mutex
	seen map[string]int
	n    atomic.Int64
}

func newBreaker(t *testing.T, mode string) *breaker {
	br := &breaker{seen: map[string]int{}}
	br.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		br.n.Add(1)
		br.mu.Lock()
		br.seen[r.Header.Get("X-Id")]++
		br.mu.Unlock()
		if mode == "hang" {
			<-r.Context().Done()
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(br.Close)
	return br
}

// A POST that was sent must not run two times, not even when the backend
// breaks the connection. A GET can go to another backend.
func TestPOSTIsSentOnce(t *testing.T) {
	x, y := newBreaker(t, "break"), newBreaker(t, "break")
	good := startBackend(t, "A", false)
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(x.Server), host(y.Server), good.addr}, oneRoute))
	codes := map[int]int{}
	for i := range 30 {
		for _, body := range []string{"data", ""} {
			req, _ := http.NewRequest("POST", f.url("/"), strings.NewReader(body))
			req.Header.Set("X-Id", fmt.Sprintf("%s-%d", body, i))
			resp, err := client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			codes[resp.StatusCode]++
		}
	}
	// Each of the two gets 5 requests until it is down.
	if codes[502] != 10 || codes[200] != 50 {
		t.Errorf("codes %v, want 10 of 502 and 50 of 200", codes)
	}
	for _, br := range []*breaker{x, y} {
		br.mu.Lock()
		for id, n := range br.seen {
			if n != 1 {
				t.Errorf("the backend got POST %s %d times", id, n)
			}
		}
		br.mu.Unlock()
	}

	// GET, with both broken backends up again.
	g := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(x.Server), host(y.Server), good.addr}, oneRoute))
	for i := range 30 {
		if code, body, _ := get(t, client(), g.url("/"), nil); code != 200 || body != "A" {
			t.Fatalf("GET %d: %d %q", i, code, body)
		}
	}
}

// When every backend fails, or every backend is slow, ferry must not multiply
// the load.
func TestNoRetryStorm(t *testing.T) {
	const requests = 1000
	run := func(mode, settings string, wantCode int) (attempts int64) {
		bs := []*breaker{newBreaker(t, mode), newBreaker(t, mode), newBreaker(t, mode)}
		f := startFerry(t, poolCfg(settings, `"health":{"interval":"1h"},`, host(bs[0].Server), host(bs[1].Server), host(bs[2].Server)))
		var wg sync.WaitGroup
		var wrong atomic.Int64
		c := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 100}}
		for range 100 {
			wg.Go(func() {
				for range requests / 100 {
					resp, err := c.Get(f.url("/"))
					if err != nil {
						wrong.Add(1)
						continue
					}
					resp.Body.Close()
					if resp.StatusCode != wantCode {
						wrong.Add(1)
					}
				}
			})
		}
		wg.Wait()
		if wrong.Load() != 0 {
			t.Errorf("%s: %d answers were not %d", mode, wrong.Load(), wantCode)
		}
		for _, b := range bs {
			attempts += b.n.Load()
		}
		return attempts
	}
	if n := run("break", "", 502); n > requests*12/10+100 {
		t.Errorf("all backends break: %d attempts for %d requests", n, requests)
	} else {
		t.Logf("all backends break: %d attempts for %d requests", n, requests)
	}
	if n := run("hang", `"response_timeout":"100ms",`, 504); n != requests {
		t.Errorf("all backends slow: %d attempts for %d requests, want the same number", n, requests)
	}
}

// Clients that send garbage or leave must not take a backend away from others.
func TestBadClientsMarkNothingDown(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err == nil && r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	}))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	for i := range 20 {
		c, err := net.Dial("tcp", f.addr)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nabcd\r\nnot a chunk\r\n")
		line := make([]byte, 12)
		if _, err := io.ReadFull(c, line); err != nil || string(line) != "HTTP/1.1 400" {
			t.Errorf("bad body: %q %v, want 400", line, err)
		}
		c.Close()

		c, _ = net.Dial("tcp", f.addr)
		fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\nabc") // leaves in the body
		c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", f.url("/slow"), nil) // leaves before the answer
		if _, err := http.DefaultClient.Do(req); err == nil {
			t.Errorf("request %d: want a timeout", i)
		}
		cancel()
	}
	want := `ferry_requests_total{route="r",code="499"} 40`
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(f.metrics(t), want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s in\n%s", want, grepLines(f.metrics(t), "ferry_requests"))
		}
	}
	if n := f.log.count("is down"); n != 0 {
		t.Error("clients marked the backend down")
	}
	if code, _, _ := get(t, client(), f.url("/"), nil); code != 200 {
		t.Errorf("status %d", code)
	}
}

// A dead backend stays down over 100 reloads, so no request fails.
func TestReloadKeepsHealth(t *testing.T) {
	a, b := startBackend(t, "A", false), startBackend(t, "B", false)
	cfg := cfgJSON(`"health":{"path":"/healthz"},`, []string{a.addr, b.addr}, oneRoute)
	f := startFerry(t, cfg)
	wait := load(t, f, 2000, 6*time.Second)
	time.Sleep(300 * time.Millisecond)
	b.kill(t)
	f.log.waitCount(t, "is down", 1, 5*time.Second)
	for i := 1; i <= 100; i++ {
		f.reload(t, cfg)
		f.log.waitCount(t, "reload ok", i, 5*time.Second)
		time.Sleep(20 * time.Millisecond)
	}
	r := wait()
	if r.Errors != 0 || r.Requests < 8000 {
		t.Errorf("%d of %d requests failed: %v %q", r.Errors, r.Requests, r.Codes, r.ErrorSamples)
	}
	if n := f.log.count("is down"); n != 1 {
		t.Errorf("marked down %d times, want 1", n)
	}
}

// Without traffic only the health check can see a dead backend. Reloads that
// come faster than the interval must not stop it.
func TestReloadsDoNotStopHealthChecks(t *testing.T) {
	a, b := startBackend(t, "A", false), startBackend(t, "B", false)
	cfg := cfgJSON(`"health":{"interval":"300ms","down_after":2,"path":"/healthz"},`, []string{a.addr, b.addr}, oneRoute)
	f := startFerry(t, cfg)
	b.kill(t)
	for i := 1; f.log.count("is down") == 0; i++ {
		if i > 60 {
			t.Fatal("not marked down after 60 reloads in 3 s")
		}
		f.reload(t, cfg)
		f.log.waitCount(t, "reload ok", i, 5*time.Second)
		time.Sleep(50 * time.Millisecond)
	}
}

// The buckets of a rate limit survive a reload, and new limits apply.
func TestReloadKeepsRateLimits(t *testing.T) {
	be := startBackend(t, "A", false)
	cfg := func(burst int) string {
		return cfgJSON("", []string{be.addr}, fmt.Sprintf(`[{"name":"r","path_prefix":"/","pool":"p","rate_limit":{"rate":0.001,"burst":%d}}]`, burst))
	}
	f := startFerry(t, cfg(1))
	for i, step := range []struct{ burst, want int }{{1, 200}, {1, 429}, {2, 200}, {2, 200}, {2, 429}} {
		f.reload(t, cfg(step.burst))
		f.log.waitCount(t, "reload ok", i+1, 5*time.Second)
		if code, _, _ := get(t, client(), f.url("/"), nil); code != step.want {
			t.Errorf("step %d: status %d, want %d", i, code, step.want)
		}
	}
}

// A wrong health path marks every backend down. The backends still answer, so
// ferry still uses them.
func TestWrongHealthPath(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
		}
	}))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"20ms","path":"/typo"},`, []string{host(be)}, oneRoute))
	f.log.waitCount(t, "is down", 1, 5*time.Second)
	if code, body, _ := get(t, client(), f.url("/"), nil); code != 200 {
		t.Errorf("status %d %q, want 200", code, body)
	}
}

// blackHole returns an address whose connections are never accepted: the queue
// of the listener is full, so the kernel drops each new one.
func blackHole(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, _ := syscall.Getsockname(fd)
	addr := fmt.Sprintf("127.0.0.1:%d", sa.(*syscall.SockaddrInet4).Port)
	for range 10 {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return addr
		}
		t.Cleanup(func() { c.Close() })
	}
	t.Skip("this kernel still takes connections")
	return ""
}

// A host that is gone does not refuse, it says nothing. connect_timeout bounds
// the wait, and each request finds the good backend, also a POST.
func TestConnectTimeout(t *testing.T) {
	be := startBackend(t, "A", false)
	f := startFerry(t, poolCfg(`"connect_timeout":"100ms",`, `"health":{"interval":"1h"},`, blackHole(t), be.addr))
	for i := range 4 {
		start := time.Now()
		resp, err := client().Post(f.url("/"), "text/plain", strings.NewReader("data"))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if d := time.Since(start); resp.StatusCode != 200 || string(b) != "A" || d > time.Second {
			t.Errorf("POST %d: %d %q after %v", i, resp.StatusCode, b, d)
		}
	}
}

// With peak_ewma a slow backend and a backend that fails at once get almost no
// traffic, and both come back when they work again.
func TestPeakEWMA(t *testing.T) {
	var bad atomic.Bool
	bad.Store(true)
	var toBad, toSlow atomic.Int64
	serve := func(h http.HandlerFunc) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return host(s)
	}
	fine := func(http.ResponseWriter, *http.Request) { time.Sleep(2 * time.Millisecond) }
	failing := serve(func(w http.ResponseWriter, r *http.Request) {
		if bad.Load() {
			toBad.Add(1)
			w.WriteHeader(500)
			return
		}
		fine(w, r)
	})
	slow := serve(func(w http.ResponseWriter, r *http.Request) {
		toSlow.Add(1)
		time.Sleep(100 * time.Millisecond)
	})
	f := startFerry(t, poolCfg(`"strategy":"peak_ewma",`, `"health":{"interval":"1h"},`, serve(fine), failing, slow, serve(fine)))
	r := load(t, f, 1000, 3*time.Second)()
	if r.Requests < 2500 || toBad.Load() > 30 || toSlow.Load() > 30 || r.Errors != toBad.Load() {
		t.Errorf("%d requests, %d failed, %d to the failing and %d to the slow backend", r.Requests, r.Errors, toBad.Load(), toSlow.Load())
	}
	if m := grepLines(f.metrics(t), "ferry_backend_latency_seconds"); strings.Count(m, "\n") != 4 {
		t.Errorf("want a latency for each backend:\n%s", m)
	}
	t.Logf("%d requests, %d to the failing and %d to the slow backend\n%s", r.Requests, toBad.Load(), toSlow.Load(), grepLines(f.metrics(t), "ferry_backend_latency"))
}

// Clients want two times what the backends can do. With max_inflight ferry
// answers what is possible fast, and refuses the rest at once.
func TestOverloadIsRefusedEarly(t *testing.T) {
	const workers, service = 4, 10 * time.Millisecond // 400 requests per second for each backend
	backend := func() string {
		free := make(chan bool, workers)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			free <- true
			defer func() { <-free }()
			time.Sleep(service)
		}))
		t.Cleanup(s.Close)
		return host(s)
	}
	f := startFerry(t, poolCfg(`"strategy":"least_requests","max_inflight":6,`, `"health":{"interval":"1h"},`, backend(), backend()))
	r, err := loadgen.Run(context.Background(), loadgen.Config{URL: f.url("/"), Concurrency: 200, Duration: 4 * time.Second, Proto: "http1", Rate: 1600})
	if err != nil {
		t.Fatal(err)
	}
	ok, refused := r.Codes[200], r.Codes[503]
	t.Logf("%d answered, %d refused, p90 %.0f µs, p99 %.0f µs", ok, refused, r.P90, r.P99)
	// 4 s at 800 per second are 3,200 answers. No request waits longer than
	// 100 ms in the line. The time in the backend comes on top.
	if ok < 2600 || len(r.Codes) != 2 || r.P99 > 200_000 {
		t.Errorf("codes %v, p90 %.0f µs, p99 %.0f µs", r.Codes, r.P90, r.P99)
	}
	// The load ends while some requests are open, and the client does not count
	// these. ferry must give back their slots soon.
	number := func(m, name string) (sum int64) {
		for _, l := range regexp.MustCompile(`(?m)^`+name+`\{.*\} (\d+)$`).FindAllStringSubmatch(m, -1) {
			n, _ := strconv.ParseInt(l[1], 10, 64)
			sum += n
		}
		return sum
	}
	var m string
	for range 100 {
		m = f.metrics(t)
		if number(m, "ferry_backend_inflight")+number(m, "ferry_waiting_requests")+number(m, "ferry_backend_open_requests") == 0 {
			if n := number(m, "ferry_refused_total"); n < refused || n > refused+200 {
				t.Errorf("ferry counts %d refused requests, the client %d", n, refused)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("requests or slots are still in use after the load:\n%s", m)
}

// Clients that send their body slowly do not take the slots from others.
func TestSlowUploadsHoldNoSlot(t *testing.T) {
	be := startBackend(t, "A", false)
	f := startFerry(t, poolCfg(`"max_inflight":2,`, `"health":{"interval":"1h"},`, be.addr))
	for range 10 {
		c, err := net.Dial("tcp", f.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 10\r\n\r\nabc")
		time.Sleep(120 * time.Millisecond)
	}
	if code, body, _ := get(t, client(), f.url("/"), nil); code != 200 || body != "A" {
		t.Errorf("%d %q while 10 clients upload slowly", code, body)
	}
	// With both slots taken, the refusal says when to come back.
	hang := newBreaker(t, "hang")
	g := startFerry(t, poolCfg(`"max_inflight":1,`, `"health":{"interval":"1h"},`, host(hang.Server)))
	go http.Get(g.url("/"))
	for hang.n.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if code, _, h := get(t, client(), g.url("/"), nil); code != 503 || h.Get("Retry-After") != "1" {
		t.Errorf("status %d, Retry-After %q, want 503 and 1", code, h.Get("Retry-After"))
	}
}

// A gRPC client opens a stream, sends one message and waits for the answer. The
// backend dies. The client must get an error, and not wait for ever.
func TestDeadBackendEndsAnOpenStream(t *testing.T) {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	got := make(chan bool, 10)
	be := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadFull(r.Body, make([]byte, 5))
		got <- true
		<-r.Context().Done()
	}))
	be.Config.Protocols = &p
	be.Start()
	defer be.Close()
	f := startFerry(t, strings.Replace(poolCfg(`"protocol":"h2c",`, `"health":{"interval":"1h"},`, host(be)), `{`, `{"h2c":true,`, 1))
	c := &http.Client{Transport: &http.Transport{Protocols: &p}}
	answers := make(chan int, 10)
	for range 10 {
		body, w := io.Pipe()
		defer w.Close()
		req, _ := http.NewRequest("POST", f.url("/pkg.Echo/Chat"), body)
		req.Header.Set("Content-Type", "application/grpc")
		go w.Write([]byte("hello"))
		go func() {
			resp, err := c.Do(req)
			if err != nil {
				answers <- 0
				return
			}
			resp.Body.Close()
			answers <- resp.StatusCode
		}()
		<-got
	}
	be.Listener.Close()
	be.CloseClientConnections()
	for range 10 {
		select {
		case code := <-answers:
			if code != 502 {
				t.Errorf("status %d, want 502", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a client still waits 3 s after its backend died")
		}
	}
	f.log.waitCount(t, "is down", 1, 3*time.Second)
}
