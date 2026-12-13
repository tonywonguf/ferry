package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
