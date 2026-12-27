package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/testpki"
)

func namedBackend(t *testing.T, name string) *httptest.Server {
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, name)
	}))
	t.Cleanup(b.Close)
	return b
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://edge.test"+path, nil))
	return rec.Code, rec.Body.String()
}

func TestReloadKeepsOldOnError(t *testing.T) {
	a, b := namedBackend(t, "A"), namedBackend(t, "B")
	cfgA := baseCfg(a.URL, nil)
	cfgA.Routes[0].PathPrefix = "/a/"
	cfgB := baseCfg(b.URL, nil)
	cfgB.Routes[0].PathPrefix = "/b/"

	var mu sync.Mutex
	next, nextErr := cfgA, error(nil)
	load := func() (*config.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return next, nextErr
	}
	set := func(c *config.Config, err error) { mu.Lock(); next, nextErr = c, err; mu.Unlock() }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, load)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, rel, "/a/x"); code != 200 || body != "A" {
		t.Fatalf("initial /a/ = %d %q", code, body)
	}

	// Load error: old routes stay.
	set(nil, errors.New("config: boom"))
	if err := rel.Reload(); err == nil {
		t.Fatal("reload with a load error must fail")
	}
	// Bad TLS files: the config parses but the cert cannot load; old routes stay.
	bad := baseCfg(b.URL, nil)
	bad.Routes[0].PathPrefix = "/b/"
	bad.TLS = &config.TLS{CertFile: "/nonexistent", KeyFile: "/nonexistent"}
	set(bad, nil)
	if err := rel.Reload(); err == nil {
		t.Fatal("reload that turns on tls must fail (needs a restart)")
	}
	if code, body := get(t, rel, "/a/x"); code != 200 || body != "A" {
		t.Errorf("after failed reloads /a/ = %d %q, want 200 A", code, body)
	}
	if code, _ := get(t, rel, "/b/x"); code != 404 {
		t.Errorf("after failed reloads /b/ = %d, want 404", code)
	}

	// Valid config: routes switch.
	set(cfgB, nil)
	if err := rel.Reload(); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, rel, "/b/x"); code != 200 || body != "B" {
		t.Errorf("after reload /b/ = %d %q, want 200 B", code, body)
	}
	if code, _ := get(t, rel, "/a/x"); code != 404 {
		t.Errorf("after reload /a/ = %d, want 404", code)
	}
}

// The config file path: an invalid file on disk keeps the old routes.
func TestReloadFromFile(t *testing.T) {
	a, b := namedBackend(t, "A"), namedBackend(t, "B")
	path := filepath.Join(t.TempDir(), "ferry.json")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	doc := func(url, prefix string) string {
		return `{"listen":":0","pools":{"p":{"backends":["` + url + `"]}},"routes":[{"name":"r","path_prefix":"` + prefix + `","pool":"p"}]}`
	}
	write(doc(a.URL, "/a/"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return config.Load(path) })
	if err != nil {
		t.Fatal(err)
	}
	write(`{"listen": `) // truncated JSON
	if err := rel.Reload(); err == nil {
		t.Fatal("invalid file must fail the reload")
	}
	write(doc(b.URL, "nope")) // fails validation: path_prefix must start with /
	if err := rel.Reload(); err == nil {
		t.Fatal("invalid config must fail the reload")
	}
	if _, body := get(t, rel, "/a/"); body != "A" {
		t.Errorf("old config lost, body %q", body)
	}
	write(doc(b.URL, "/b/"))
	if err := rel.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, rel, "/b/"); body != "B" {
		t.Errorf("new config not active, body %q", body)
	}
}

func TestReloadRestartOnlyChanges(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	cert, key := ca.Issue(t, "srv", false)
	be := namedBackend(t, "A")
	plain := baseCfg(be.URL, nil)
	withTLS := baseCfg(be.URL, nil)
	withTLS.TLS = &config.TLS{CertFile: cert, KeyFile: key}
	withMTLS := baseCfg(be.URL, nil)
	withMTLS.TLS = &config.TLS{CertFile: cert, KeyFile: key, ClientCAFile: ca.CAFile}

	cur := withTLS
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return cur, nil })
	if err != nil {
		t.Fatal(err)
	}
	if rel.TLSConfig() == nil {
		t.Fatal("tls config missing")
	}
	for name, c := range map[string]*config.Config{"tls off": plain, "mtls on": withMTLS} {
		cur = c
		if err := rel.Reload(); err == nil {
			t.Errorf("%s: want restart-required error", name)
		}
	}
	// A reload with the same shape still works, and picks up new cert files.
	cert2, key2 := ca.Issue(t, "srv2", false)
	cur = baseCfg(be.URL, nil)
	cur.TLS = &config.TLS{CertFile: cert2, KeyFile: key2}
	if err := rel.Reload(); err != nil {
		t.Fatal(err)
	}
	got, err := rel.TLSConfig().GetConfigForClient(nil)
	if err != nil || got.Certificates[0].Leaf != nil && got.Certificates[0].Leaf.Subject.CommonName != "srv2" {
		t.Errorf("new certificate not active: %v", err)
	}
}

// 2,000 requests through a real listener while the config is swapped 20 times.
func TestReloadSwapLosesNoRequests(t *testing.T) {
	a, b := namedBackend(t, "A"), namedBackend(t, "B")
	cfgs := [2]*config.Config{baseCfg(a.URL, nil), baseCfg(b.URL, nil)}
	var which atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return cfgs[which.Load()%2], nil })
	if err != nil {
		t.Fatal(err)
	}
	_, addr := startFerry2(t, rel)

	const total, workers, swaps = 2000, 16, 20
	var sent, errs, bad atomic.Int64
	seen := [2]atomic.Int64{}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: workers}}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sent.Add(1) <= total {
				resp, err := client.Get("http://" + addr + "/")
				if err != nil {
					errs.Add(1)
					continue
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				switch {
				case err != nil || resp.StatusCode != 200:
					errs.Add(1)
				case string(body) == "A":
					seen[0].Add(1)
				case string(body) == "B":
					seen[1].Add(1)
				default:
					bad.Add(1)
				}
			}
		}()
	}
	for i := 1; i <= swaps; i++ {
		for sent.Load() < int64(i*total/(swaps+1)) { // spread the swaps over the run
			time.Sleep(time.Millisecond)
		}
		which.Add(1)
		if err := rel.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	if errs.Load() != 0 || bad.Load() != 0 {
		t.Fatalf("errors = %d, bad bodies = %d, want 0", errs.Load(), bad.Load())
	}
	if n := seen[0].Load() + seen[1].Load(); n != total {
		t.Errorf("completed = %d, want %d", n, total)
	}
	if seen[0].Load() == 0 || seen[1].Load() == 0 {
		t.Errorf("swap did not take effect: A=%d B=%d", seen[0].Load(), seen[1].Load())
	}
}

// A reload keeps what did not change: pools, connections and rate limiters.
func TestReloadKeepsWhatDidNotChange(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.pem")
	dir := t.TempDir()
	writeCA := func(from string) {
		pem, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ca, pem, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCA(testpki.NewCA(t, dir).CAFile)
	mk := func(change func(*config.Config)) *config.Config {
		c := &config.Config{
			Health: config.Health{Interval: config.Duration(time.Hour)},
			Pools: map[string]config.Pool{
				"p": {Backends: []string{"http://a", "http://b"}},
				"s": {Backends: []string{"https://a"}, TLSCAFile: ca},
			},
			Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p", RateLimit: &config.RateLimit{Rate: 1, Burst: 1}}, {Name: "free", PathPrefix: "/free", Pool: "s"}},
		}
		if change != nil {
			change(c)
		}
		return c
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, err := NewServer(mk(nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	first.Start(ctx, nil)

	type kept struct{ pool, connections, limiter bool }
	setPool := func(f func(*config.Pool)) func(*config.Config) {
		return func(c *config.Config) { p := c.Pools["p"]; f(&p); c.Pools["p"] = p }
	}
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   kept
	}{
		"nothing":          {nil, kept{true, true, true}},
		"backends":         {setPool(func(p *config.Pool) { p.Backends = []string{"http://c"} }), kept{true, true, true}},
		"response timeout": {setPool(func(p *config.Pool) { p.ResponseTimeout = 5 }), kept{false, false, true}},
		"connect timeout":  {setPool(func(p *config.Pool) { p.ConnectTimeout = 5 }), kept{false, false, true}},
		"protocol":         {setPool(func(p *config.Pool) { p.Protocol = "h2c" }), kept{false, false, true}},
		"rate":             {func(c *config.Config) { c.Routes[0].RateLimit.Rate = 2 }, kept{true, true, false}},
		"burst":            {func(c *config.Config) { c.Routes[0].RateLimit.Burst = 2 }, kept{true, true, false}},
		"route name":       {func(c *config.Config) { c.Routes[0].Name = "x" }, kept{true, true, false}},
	} {
		srv, err := NewServer(mk(tc.change), nil, first)
		if err != nil {
			t.Fatal(err)
		}
		rs := srv.routes["r"]
		if rs == nil {
			rs = srv.routes["x"]
		}
		got := kept{srv.pools["p"].pool == first.pools["p"].pool, srv.pools["p"].base == first.pools["p"].base, rs.limiter == first.routes["r"].limiter}
		if got != tc.want {
			t.Errorf("%s changed: kept %+v, want %+v", name, got, tc.want)
		}
	}
	// A route that had no limit gets a new one.
	limited, err := NewServer(mk(func(c *config.Config) { c.Routes[1].RateLimit = &config.RateLimit{Rate: 1, Burst: 1} }), nil, first)
	if err != nil || limited.routes["free"].limiter == nil {
		t.Errorf("no limiter for the route: %v", err)
	}

	// New contents of the CA file need new connections. A missing file is an error.
	same, _ := NewServer(mk(nil), nil, first)
	writeCA(testpki.NewCA(t, t.TempDir()).CAFile)
	other, _ := NewServer(mk(nil), nil, first)
	if same.pools["s"].base != first.pools["s"].base || other.pools["s"].base == first.pools["s"].base {
		t.Error("the connections must depend on the contents of the CA file")
	}
	os.Remove(ca)
	if _, err := NewServer(mk(nil), nil, first); err == nil {
		t.Error("want an error for the missing CA file")
	}
}

// When a pool leaves the configuration, its health checks and its idle
// connections end.
func TestReloadStopsOldPools(t *testing.T) {
	gone := config.Pool{Backends: []string{"http://127.0.0.1:1"}}
	t.Run("other name", func(t *testing.T) { testStopsOldPool(t, "q", gone) })
	gone.ConnectTimeout = config.Duration(time.Second)
	t.Run("other connections", func(t *testing.T) { testStopsOldPool(t, "p", gone) })
}

// testStopsOldPool replaces the pool p by next with a reload.
func testStopsOldPool(t *testing.T, name string, next config.Pool) {
	var checks atomic.Int64
	open := map[net.Conn]bool{}
	var mu sync.Mutex
	be := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { checks.Add(1) }))
	be.Config.ConnState = func(c net.Conn, st http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if st == http.StateClosed {
			delete(open, c)
		} else {
			open[c] = true
		}
	}
	be.Start()
	defer be.Close()
	health := config.Health{Interval: config.Duration(5 * time.Millisecond), Timeout: config.Duration(time.Second), Path: "/", DownAfter: 1, UpAfter: 1}
	route := []config.Route{{Name: "r", PathPrefix: "/", Pool: "p"}}
	cur := &config.Config{Health: health, Pools: map[string]config.Pool{"p": {Backends: []string{be.URL}}}, Routes: route}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return cur, nil })
	if err != nil {
		t.Fatal(err)
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no %s", what)
			}
		}
	}
	wait("health check", func() bool { return checks.Load() > 2 })
	cur = &config.Config{Health: health, Pools: map[string]config.Pool{name: next}, Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: name}}}
	if err := rel.Reload(); err != nil {
		t.Fatal(err)
	}
	wait("end of the connections", func() bool { mu.Lock(); defer mu.Unlock(); return len(open) == 0 })
	n := checks.Load()
	time.Sleep(50 * time.Millisecond)
	if d := checks.Load() - n; d > 1 {
		t.Errorf("%d health checks of a pool that is gone", d)
	}
}

// The listeners cannot change without a restart, so the log must say it.
func TestReloadLogsRestartOnlyChanges(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	be := namedBackend(t, "A")
	cur := baseCfg(be.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return cur, nil })
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*config.Config){
		"nothing": func(*config.Config) {}, "listen": func(c *config.Config) { c.Listen = ":1" },
		"admin": func(c *config.Config) { c.AdminListen = ":2" }, "h2c": func(c *config.Config) { c.H2C = true },
	} {
		cur = baseCfg(be.URL, nil)
		if err := rel.Reload(); err != nil {
			t.Fatal(err)
		}
		logged.Reset()
		cur = baseCfg(be.URL, nil)
		change(cur)
		if err := rel.Reload(); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(logged.String(), "need a restart"); got != (name != "nothing") {
			t.Errorf("%s changed: log %q", name, logged.String())
		}
	}
}
