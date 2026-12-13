package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/bench/loadgen"
	"github.com/tonywonguf/ferry/internal/auth"
	"github.com/tonywonguf/ferry/internal/testpki"
)

func client() *http.Client { return &http.Client{Timeout: 5 * time.Second} }

// A request goes through to the backend; prefixes match on segment boundaries;
// X-Forwarded-For from a client is replaced unless the peer is trusted.
func TestProxy200(t *testing.T) {
	be := startBackend(t, "A", false)
	routes := `[{"name":"api","path_prefix":"/api","pool":"p"}]`
	f := startFerry(t, cfgJSON("", []string{be.addr}, routes))
	c := client()

	if code, body, _ := get(t, c, f.url("/api/x"), nil); code != 200 || body != "A" {
		t.Errorf("/api/x = %d %q, want 200 A", code, body)
	}
	if code, body, _ := get(t, c, f.url("/api"), nil); code != 200 || body != "A" {
		t.Errorf("/api = %d %q, want 200 A", code, body)
	}
	if code, _, _ := get(t, c, f.url("/apix"), nil); code != 404 {
		t.Errorf("/apix = %d, want 404 (no segment boundary)", code)
	}
	if _, body, _ := get(t, c, f.url("/api/headers"), map[string]string{"X-Forwarded-For": "6.6.6.6"}); body != "127.0.0.1" {
		t.Errorf("untrusted XFF: backend saw %q, want only 127.0.0.1", body)
	}
	code, body, _ := get(t, c, f.url("/metrics"), nil)
	for _, want := range []string{`ferry_requests_total{route="api",code="200"} 3`, `ferry_requests_total{route="unmatched",code="404"} 1`,
		`ferry_backend_up{pool="p",backend="http://` + be.addr + `"} 1`} {
		if code != 200 || !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}

	trusted := startFerry(t, cfgJSON(`"trusted_proxies":["127.0.0.1/32"],`, []string{be.addr}, routes))
	if _, body, _ := get(t, c, trusted.url("/api/headers"), map[string]string{"X-Forwarded-For": "203.0.113.9"}); body != "203.0.113.9, 127.0.0.1" {
		t.Errorf("trusted XFF: backend saw %q", body)
	}
}

func TestJWT401(t *testing.T) {
	be := startBackend(t, "A", false)
	secret := []byte("e2e-secret")
	routes := `[{"name":"api","path_prefix":"/","pool":"p","auth":{"type":"jwt","secret_env":"FERRY_E2E_SECRET"}}]`
	f := startFerry(t, cfgJSON("", []string{be.addr}, routes), "FERRY_E2E_SECRET="+string(secret))
	c := client()
	now := time.Now().Unix()
	tests := []struct {
		name, auth string
		want       int
	}{
		{"missing", "", 401},
		{"not bearer", "Basic YTpi", 401},
		{"garbage", "Bearer x.y.z", 401},
		{"wrong secret", "Bearer " + auth.SignHS256(map[string]any{"sub": "a", "exp": now + 60}, []byte("other")), 401},
		{"no exp", "Bearer " + auth.SignHS256(map[string]any{"sub": "a"}, secret), 401},
		{"expired", "Bearer " + auth.SignHS256(map[string]any{"sub": "a", "exp": now - 600}, secret), 401},
		{"valid", "Bearer " + auth.SignHS256(map[string]any{"sub": "a", "exp": now + 60}, secret), 200},
	}
	for _, tc := range tests {
		h := map[string]string{}
		if tc.auth != "" {
			h["Authorization"] = tc.auth
		}
		code, body, hdr := get(t, c, f.url("/x"), h)
		if code != tc.want {
			t.Errorf("%s: code = %d, want %d", tc.name, code, tc.want)
		}
		if code == 401 && hdr.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: WWW-Authenticate = %q", tc.name, hdr.Get("WWW-Authenticate"))
		}
		if code == 200 && body != "A" {
			t.Errorf("%s: body %q", tc.name, body)
		}
	}
}

func TestRateLimit429(t *testing.T) {
	be := startBackend(t, "A", false)
	routes := `[{"name":"r","path_prefix":"/","pool":"p","rate_limit":{"rate":2,"burst":3}}]`
	f := startFerry(t, cfgJSON("", []string{be.addr}, routes))
	c := client()
	for i := 0; i < 3; i++ {
		if code, _, _ := get(t, c, f.url("/"), nil); code != 200 {
			t.Fatalf("request %d within burst: %d", i, code)
		}
	}
	code, _, hdr := get(t, c, f.url("/"), nil)
	if code != 429 || hdr.Get("Retry-After") != "1" {
		t.Fatalf("over quota: code %d Retry-After %q, want 429 and 1", code, hdr.Get("Retry-After"))
	}
	time.Sleep(600 * time.Millisecond) // 2 tokens/s: one token is back
	if code, _, _ := get(t, c, f.url("/"), nil); code != 200 {
		t.Errorf("after refill: %d, want 200", code)
	}
}

// A backend process is killed under load. Requests can fail only until the
// health checker marks it down; the window must fit the configured detection
// time.
func TestFailoverOnKill(t *testing.T) {
	a := startBackend(t, "A", false)
	b := startBackend(t, "B", false)
	const interval, timeout, downAfter = 100 * time.Millisecond, 200 * time.Millisecond, 2
	health := fmt.Sprintf(`"health":{"interval":"%s","timeout":"%s","path":"/healthz","down_after":%d,"up_after":1},`, interval, timeout, downAfter)
	f := startFerry(t, cfgJSON(health, []string{a.addr, b.addr}, `[{"name":"r","path_prefix":"/","pool":"p"}]`))

	type rec struct {
		start, end time.Time
		ok         bool
		body       string
	}
	var mu sync.Mutex
	var recs []rec
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 8}}
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				r := rec{start: time.Now()}
				resp, err := c.Get(f.url("/"))
				if err != nil {
					r.body = "error: " + err.Error()
				}
				if err == nil {
					bb, rerr := io.ReadAll(resp.Body)
					resp.Body.Close()
					r.ok = rerr == nil && resp.StatusCode == 200
					r.body = string(bb)
				}
				r.end = time.Now()
				mu.Lock()
				recs = append(recs, r)
				mu.Unlock()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	time.Sleep(500 * time.Millisecond)
	killAt := time.Now()
	b.kill(t)
	downRe := regexp.MustCompile(`ferry_backend_up\{pool="p",backend="http://` + regexp.QuoteMeta(b.addr) + `"\} 0`)
	var downAt time.Time
	for time.Since(killAt) < 5*time.Second {
		resp, err := http.Get(f.url("/metrics"))
		if err == nil {
			bb, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if downRe.Match(bb) {
				downAt = time.Now()
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if downAt.IsZero() {
		cancel()
		wg.Wait()
		t.Fatal("backend B never marked down")
	}
	time.Sleep(time.Second)
	cancel()
	wg.Wait()

	var failedBefore, after, failedAfter, fromB int
	var lastFail time.Time
	for _, r := range recs {
		if !r.ok && r.end.After(lastFail) {
			lastFail = r.end
		}
		if r.start.After(downAt) {
			after++
			if !r.ok {
				failedAfter++
				if failedAfter <= 3 {
					t.Logf("failed after mark-down (+%v): %q", r.start.Sub(downAt), r.body)
				}
			}
			if r.body == "B" {
				fromB++
			}
		} else if !r.ok {
			failedBefore++
		}
	}
	detect := downAt.Sub(killAt)
	// Worst case: down_after failed probes, each started at most one interval
	// apart and taking up to timeout, plus the metrics poll period.
	bound := time.Duration(downAfter+1)*interval + timeout + 200*time.Millisecond
	t.Logf("kill->marked down %v (bound %v); failed requests before mark-down %d; last failure %v after kill; %d requests after mark-down, %d failed",
		detect.Round(time.Millisecond), bound, failedBefore, lastFail.Sub(killAt).Round(time.Millisecond), after, failedAfter)
	if detect > bound {
		t.Errorf("detection window %v exceeds bound %v", detect, bound)
	}
	if lastFail.Sub(killAt) > bound {
		t.Errorf("failures went on for %v after the kill, bound %v", lastFail.Sub(killAt), bound)
	}
	if failedAfter != 0 || fromB != 0 {
		t.Errorf("after mark-down: %d failed, %d from B, want 0 and 0", failedAfter, fromB)
	}
	if after < 100 {
		t.Errorf("only %d requests after mark-down: load too low to show anything", after)
	}
}

func TestMTLS(t *testing.T) {
	be := startBackend(t, "A", false)
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	srvCert, srvKey := ca.Issue(t, "server", false)
	cliCert, cliKey := ca.Issue(t, "client-ok", true)
	other := testpki.NewCA(t, t.TempDir())
	badCert, badKey := other.Issue(t, "client-other-ca", true)

	tlsCfg := fmt.Sprintf(`"tls":{"cert_file":%q,"key_file":%q,"client_ca_file":%q},`, srvCert, srvKey, ca.CAFile)
	f := startFerry(t, cfgJSON(tlsCfg, []string{be.addr}, `[{"name":"r","path_prefix":"/","pool":"p"}]`))
	url := "https://" + f.addr + "/"

	mk := func(cert, key string) *http.Client {
		roots := x509.NewCertPool()
		roots.AddCert(ca.Cert)
		tc := &tls.Config{RootCAs: roots}
		if cert != "" {
			kp, err := tls.LoadX509KeyPair(cert, key)
			if err != nil {
				t.Fatal(err)
			}
			tc.Certificates = []tls.Certificate{kp}
		}
		var p http.Protocols
		p.SetHTTP1(true)
		p.SetHTTP2(true)
		return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tc, Protocols: &p}}
	}
	for name, c := range map[string]*http.Client{"no client cert": mk("", ""), "cert from another CA": mk(badCert, badKey)} {
		resp, err := c.Get(url)
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: got status %d, want a TLS failure", name, resp.StatusCode)
		}
	}
	resp, err := mk(cliCert, cliKey).Get(url)
	if err != nil {
		t.Fatalf("valid client cert: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "A" || resp.ProtoMajor != 2 {
		t.Errorf("valid client cert: %d %q %s, want 200 A over HTTP/2", resp.StatusCode, b, resp.Proto)
	}
}

// A gRPC-shaped call over h2c end to end: HTTP/2 both sides, framed body
// echoed, grpc-status and grpc-message trailers passed through.
func TestGRPCh2c(t *testing.T) {
	be := startBackend(t, "G", true)
	cfg := `{"listen":"127.0.0.1:0","h2c":true,"pools":{"p":{"protocol":"h2c","backends":["http://` + be.addr + `"]}},` +
		`"routes":[{"name":"grpc","path_prefix":"/pkg.Echo","pool":"p"}]}`
	f := startFerry(t, cfg)
	c, err := loadgen.NewClient("h2c", 1, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	msg := loadgen.Frame([]byte("hello grpc"))
	req, _ := http.NewRequest("POST", f.url("/pkg.Echo/Say"), bytes.NewReader(msg))
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.Header.Set("TE", "trailers")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.ProtoMajor != 2 || resp.Header.Get("Content-Type") != "application/grpc" {
		t.Errorf("status %d proto %s content-type %q", resp.StatusCode, resp.Proto, resp.Header.Get("Content-Type"))
	}
	if !bytes.Equal(b, msg) {
		t.Errorf("body = %q, want the echoed frame", b)
	}
	if resp.Trailer.Get("Grpc-Status") != "0" || resp.Trailer.Get("Grpc-Message") != "ok" {
		t.Errorf("trailers = %v", resp.Trailer)
	}
}

// SIGHUP to the real process 25 times while the load generator runs: no
// request may fail, and both configs must have served traffic.
func TestSIGHUPReloadUnderLoad(t *testing.T) {
	a := startBackend(t, "A", false)
	b := startBackend(t, "B", false)
	routes := `[{"name":"r","path_prefix":"/","pool":"p"}]`
	cfgs := [2]string{cfgJSON("", []string{a.addr}, routes), cfgJSON("", []string{b.addr}, routes)}
	f := startFerry(t, cfgs[0])

	var seenA, seenB atomic.Int64
	done := make(chan struct{})
	var res *loadgen.Result
	var runErr error
	go func() {
		defer close(done)
		res, runErr = loadgen.Run(context.Background(), loadgen.Config{
			URL: f.url("/"), Concurrency: 8, Duration: 6 * time.Second, Proto: "http1",
			Check: func(_ *http.Response, body []byte) error {
				switch string(body) {
				case "A":
					seenA.Add(1)
				case "B":
					seenB.Add(1)
				default:
					return fmt.Errorf("unexpected body %q", body)
				}
				return nil
			},
		})
	}()
	const reloads = 25
	time.Sleep(500 * time.Millisecond)
	for i := 1; i <= reloads; i++ {
		f.reload(t, cfgs[i%2])
		f.log.waitCount(t, "reload ok", i, 5*time.Second)
		time.Sleep(150 * time.Millisecond)
	}
	<-done
	if runErr != nil {
		t.Fatal(runErr)
	}
	t.Logf("%d requests, %d errors, codes %v, A=%d B=%d, %d reloads", res.Requests, res.Errors, res.Codes, seenA.Load(), seenB.Load(), f.log.count("reload ok"))
	if res.Errors != 0 {
		t.Errorf("%d failed requests across %d reloads, samples %q", res.Errors, reloads, res.ErrorSamples)
	}
	if res.Requests < 1000 || seenA.Load() == 0 || seenB.Load() == 0 {
		t.Errorf("load too small or swap had no effect: requests %d A=%d B=%d", res.Requests, seenA.Load(), seenB.Load())
	}
	if n := f.log.count("reload failed"); n != 0 {
		t.Errorf("%d reloads failed", n)
	}
}

// An invalid file on SIGHUP is logged and the old config keeps serving.
func TestSIGHUPInvalidConfigKeepsServing(t *testing.T) {
	a := startBackend(t, "A", false)
	b := startBackend(t, "B", false)
	routes := `[{"name":"r","path_prefix":"/","pool":"p"}]`
	f := startFerry(t, cfgJSON("", []string{a.addr}, routes))
	c := client()
	bad := []string{
		`{"listen": `, // truncated JSON
		cfgJSON("", []string{b.addr}, `[{"name":"r","path_prefix":"/","pool":"nope"}]`), // unknown pool
		cfgJSON("", []string{b.addr}, `[{"name":"r","path_prefix":"/","pool":"p","auth":{"type":"jwt","secret_env":"FERRY_E2E_UNSET"}}]`),
	}
	for i, cfg := range bad {
		f.reload(t, cfg)
		f.log.waitCount(t, "reload failed", i+1, 5*time.Second)
		if code, body, _ := get(t, c, f.url("/"), nil); code != 200 || body != "A" {
			t.Fatalf("after invalid config %d: %d %q, want 200 A", i, code, body)
		}
	}
	f.reload(t, cfgJSON("", []string{b.addr}, routes))
	f.log.waitCount(t, "reload ok", 1, 5*time.Second)
	if code, body, _ := get(t, c, f.url("/"), nil); code != 200 || body != "B" {
		t.Errorf("after a valid reload: %d %q, want 200 B", code, body)
	}
}
