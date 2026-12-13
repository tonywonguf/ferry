package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/testpki"
)

// startFerry runs ferry from cfg on a listener like main does.
func startFerry(t *testing.T, cfg *config.Config) (*Reloader, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rel, err := NewReloader(ctx, func() (*config.Config, error) { return cfg, nil })
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return rel, startListener(t, rel)
}

func startFerry2(t *testing.T, rel *Reloader) (*Reloader, string) { return rel, startListener(t, rel) }

func startListener(t *testing.T, rel *Reloader) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := newHTTPServer(rel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if hs.TLSConfig != nil {
			hs.ServeTLS(ln, "", "")
		} else {
			hs.Serve(ln)
		}
	}()
	t.Cleanup(func() { hs.Close(); <-done })
	return ln.Addr().String()
}

func echoBackend(t *testing.T) *httptest.Server {
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proto=" + strconv.Itoa(r.ProtoMajor)))
	}))
	t.Cleanup(b.Close)
	return b
}

func baseCfg(backend string, rl *config.RateLimit) *config.Config {
	return &config.Config{
		Listen: "127.0.0.1:0",
		Health: config.Health{Interval: config.Duration(time.Hour), Timeout: config.Duration(time.Second), Path: "/", DownAfter: 3, UpAfter: 2},
		Pools:  map[string]config.Pool{"p": {Backends: []string{backend}, Protocol: config.ProtoHTTP1}},
		Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p", RateLimit: rl, Auth: config.Auth{Type: "none"}}},
	}
}

func tlsClient(t *testing.T, ca *testpki.CA, cert, key string) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	tc := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if cert != "" {
		c, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			t.Fatal(err)
		}
		tc.Certificates = []tls.Certificate{c}
	}
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	tr := &http.Transport{TLSClientConfig: tc, Protocols: &p}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

func TestTLSTerminationHTTP2(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	cert, key := ca.Issue(t, "srv", false)
	cfg := baseCfg(echoBackend(t).URL, nil)
	cfg.TLS = &config.TLS{CertFile: cert, KeyFile: key}
	_, addr := startFerry(t, cfg)

	resp, err := tlsClient(t, ca, "", "").Get("https://" + addr + "/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.TLS == nil {
		t.Errorf("client proto = %s, tls = %v; want HTTP/2 over TLS", resp.Proto, resp.TLS != nil)
	}
	if string(body) != "proto=1" {
		t.Errorf("backend saw %q, want HTTP/1.1", body)
	}

	// TLS 1.1 must be refused.
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS11})
	if err == nil {
		conn.Close()
		t.Error("TLS 1.1 handshake succeeded")
	}
}

func TestMTLS(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	cert, key := ca.Issue(t, "srv", false)
	aCert, aKey := ca.Issue(t, "alice", true)
	bCert, bKey := ca.Issue(t, "bob", true)
	other := testpki.NewCA(t, t.TempDir())
	eCert, eKey := other.Issue(t, "eve", true)

	cfg := baseCfg(echoBackend(t).URL, &config.RateLimit{Rate: 0.0001, Burst: 1})
	cfg.TLS = &config.TLS{CertFile: cert, KeyFile: key, ClientCAFile: ca.CAFile}
	_, addr := startFerry(t, cfg)
	url := "https://" + addr + "/"

	if resp, err := tlsClient(t, ca, "", "").Get(url); err == nil {
		resp.Body.Close()
		t.Fatalf("request without client cert succeeded with %d", resp.StatusCode)
	}
	if resp, err := tlsClient(t, ca, eCert, eKey).Get(url); err == nil {
		resp.Body.Close()
		t.Fatalf("request with cert from another CA succeeded with %d", resp.StatusCode)
	}
	alice, bob := tlsClient(t, ca, aCert, aKey), tlsClient(t, ca, bCert, bKey)
	code := func(c *http.Client) int {
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// The rate-limit key is the cert subject: each client has its own bucket (burst 1).
	got := []int{code(alice), code(alice), code(bob), code(bob)}
	want := []int{200, 429, 200, 429}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status sequence = %v, want %v", got, want)
		}
	}
}

func TestH2CListener(t *testing.T) {
	cfg := baseCfg(echoBackend(t).URL, nil)
	cfg.H2C = true
	_, addr := startFerry(t, cfg)

	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	c := &http.Client{Transport: &http.Transport{Protocols: &p}, Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Errorf("proto = %s, want HTTP/2 (h2c)", resp.Proto)
	}
	// HTTP/1.1 clients still work on the same port.
	resp, err = http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 1 || resp.StatusCode != 200 {
		t.Errorf("http1 client got %s %d", resp.Proto, resp.StatusCode)
	}
}

func TestBackendProtocols(t *testing.T) {
	// h2c backend.
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	h2c := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proto=" + strconv.Itoa(r.ProtoMajor)))
	}))
	h2c.Config.Protocols = &p
	h2c.Start()
	defer h2c.Close()

	// TLS backend with HTTP/2.
	tb := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proto=" + strconv.Itoa(r.ProtoMajor)))
	}))
	tb.EnableHTTP2 = true
	tb.StartTLS()
	defer tb.Close()
	caFile := filepath.Join(t.TempDir(), "b.pem")
	writeCert(t, caFile, tb.Certificate())

	cases := []struct {
		name string
		pool config.Pool
		want string
	}{
		{"http1", config.Pool{Backends: []string{echoBackend(t).URL}, Protocol: config.ProtoHTTP1}, "proto=1"},
		{"h2c", config.Pool{Backends: []string{h2c.URL}, Protocol: config.ProtoH2C}, "proto=2"},
		{"h2 tls", config.Pool{Backends: []string{tb.URL}, Protocol: config.ProtoH2, TLSCAFile: caFile}, "proto=2"},
		{"http1 tls", config.Pool{Backends: []string{tb.URL}, Protocol: config.ProtoHTTP1, TLSCAFile: caFile}, "proto=1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := baseCfg("http://unused", nil)
			cfg.Pools["p"] = c.pool
			_, addr := startFerry(t, cfg)
			resp, err := http.Get("http://" + addr + "/")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || strings.TrimSpace(string(b)) != c.want {
				t.Errorf("got %d %q, want 200 %q", resp.StatusCode, b, c.want)
			}
		})
	}
}

func writeCert(t *testing.T, path string, c *x509.Certificate) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIsGRPC(t *testing.T) {
	for ct, want := range map[string]bool{
		"application/grpc": true, "application/grpc+proto": true, "Application/GRPC+json": true,
		"application/grpc;charset=x": true, "application/grpc-web": false, "application/json": false, "": false,
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Content-Type", ct)
		if isGRPC(r) != want {
			t.Errorf("isGRPC(%q) = %v, want %v", ct, !want, want)
		}
	}
}
