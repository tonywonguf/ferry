package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/auth"
	"github.com/tonywonguf/ferry/internal/config"
)

func TestServer(t *testing.T) {
	var gotHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.Write([]byte("hello " + r.URL.Path))
	}))
	defer backend.Close()

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	secret := []byte("s3cret")
	cfg := &config.Config{
		Pools: map[string]config.Pool{
			"up":   {Backends: []string{backend.URL}},
			"down": {Backends: []string{dead.URL}},
		},
		Routes: []config.Route{
			{Name: "api", PathPrefix: "/api/", Pool: "up",
				RateLimit: &config.RateLimit{Rate: 0.001, Burst: 2},
				Auth:      config.Auth{Type: "jwt", Secret: secret}},
			{Name: "dead", PathPrefix: "/dead/", Pool: "down", Auth: config.Auth{Type: "none"}},
		},
	}
	fixed := time.Unix(1_700_000_000, 0)
	srv, err := NewServer(cfg, func() time.Time { return fixed }, nil)
	if err != nil {
		t.Fatal(err)
	}

	tok := auth.SignHS256(map[string]any{"sub": "alice", "exp": fixed.Unix() + 60}, secret)
	expired := auth.SignHS256(map[string]any{"sub": "alice", "exp": fixed.Unix() - 600}, secret)
	do := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://edge.test"+path, nil)
		req.RemoteAddr = "192.0.2.1:5555"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	steps := []struct {
		name, path, token string
		code              int
	}{
		{"no token", "/api/x", "", 401},
		{"expired token", "/api/x", expired, 401},
		{"bad token", "/api/x", "garbage", 401},
		{"ok 1", "/api/x", tok, 200},
		{"ok 2", "/api/y", tok, 200},
		{"limited", "/api/x", tok, 429},
		{"all backends down", "/dead/z", "", 502},
		{"no route", "/nowhere", "", 404},
	}
	for _, st := range steps {
		rec := do(st.path, st.token)
		if rec.Code != st.code {
			t.Fatalf("%s: code = %d, want %d (%s)", st.name, rec.Code, st.code, rec.Body.String())
		}
		switch st.name {
		case "ok 1":
			if rec.Body.String() != "hello /api/x" || gotHost != "edge.test" {
				t.Errorf("body=%q host=%q", rec.Body.String(), gotHost)
			}
		case "limited":
			if ra := rec.Header().Get("Retry-After"); ra != "1000" {
				t.Errorf("Retry-After = %q", ra)
			}
		case "no token":
			if rec.Header().Get("WWW-Authenticate") == "" {
				t.Error("missing WWW-Authenticate")
			}
		}
	}

	m := httptest.NewRecorder()
	srv.ServeMetrics(m, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`ferry_requests_total{route="api",code="200"} 2`,
		`ferry_requests_total{route="api",code="401"} 3`,
		`ferry_requests_total{route="api",code="429"} 1`,
		`ferry_requests_total{route="dead",code="502"} 1`,
		`ferry_backend_up{pool="down",backend="` + dead.URL + `"} 1`,
		`ferry_backend_open_requests{pool="down",backend="` + dead.URL + `"} 0`,
		`ferry_retries_total{pool="down"} 0`,
		"# TYPE ferry_retries_denied_total counter\nferry_retries_denied_total{pool=\"down\"} 0\n",
		`ferry_backend_up{pool="up",backend="` + backend.URL + `"} 1`,
		"# TYPE ferry_backend_up gauge\n",
	} {
		if !strings.Contains(m.Body.String(), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

func TestRateLimitPerSubjectAndIP(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()
	secret := []byte("k")
	cfg := &config.Config{
		Pools: map[string]config.Pool{"p": {Backends: []string{backend.URL}}},
		Routes: []config.Route{
			{Name: "ip", PathPrefix: "/ip/", Pool: "p", RateLimit: &config.RateLimit{Rate: 0.001, Burst: 1}, Auth: config.Auth{Type: "none"}},
			{Name: "jwt", PathPrefix: "/jwt/", Pool: "p", RateLimit: &config.RateLimit{Rate: 0.001, Burst: 1}, Auth: config.Auth{Type: "jwt", Secret: secret}},
		},
	}
	srv, _ := NewServer(cfg, nil, nil)
	get := func(path, addr, tok string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = addr
		if tok != "" {
			req.Header.Set("Authorization", "bearer "+tok)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if get("/ip/", "192.0.2.1:1", "") != 200 || get("/ip/", "192.0.2.1:2", "") != 429 || get("/ip/", "192.0.2.2:1", "") != 200 {
		t.Error("ip keying wrong (port must not matter, address must)")
	}
	exp := time.Now().Add(time.Hour).Unix()
	a := auth.SignHS256(map[string]any{"sub": "a", "exp": exp}, secret)
	b := auth.SignHS256(map[string]any{"sub": "b", "exp": exp}, secret)
	if get("/jwt/", "192.0.2.1:1", a) != 200 || get("/jwt/", "192.0.2.9:1", a) != 429 || get("/jwt/", "192.0.2.1:1", b) != 200 {
		t.Error("subject keying wrong")
	}
}

func TestBackendError502(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close() // connection refused
	cfg := &config.Config{
		Pools:  map[string]config.Pool{"p": {Backends: []string{url}}},
		Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p", Auth: config.Auth{Type: "none"}}},
	}
	srv, _ := NewServer(cfg, nil, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 502 {
		t.Fatalf("code = %d", rec.Code)
	}
}

// exp is required unless the route sets require_exp to false.
func TestJWTRequireExp(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()
	secret := []byte("k")
	no := false
	cfg := &config.Config{
		Pools: map[string]config.Pool{"p": {Backends: []string{backend.URL}}},
		Routes: []config.Route{
			{Name: "strict", PathPrefix: "/strict", Pool: "p", Auth: config.Auth{Type: "jwt", Secret: secret}},
			{Name: "lax", PathPrefix: "/lax", Pool: "p", Auth: config.Auth{Type: "jwt", Secret: secret, RequireExp: &no}},
		},
	}
	srv, err := NewServer(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	noExp := auth.SignHS256(map[string]any{"sub": "a"}, secret)
	withExp := auth.SignHS256(map[string]any{"sub": "a", "exp": time.Now().Add(time.Minute).Unix()}, secret)
	get := func(path, tok string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		path, tok string
		want      int
	}{
		{"/strict", noExp, 401},
		{"/strict", withExp, 200},
		{"/lax", noExp, 200},
		{"/lax", withExp, 200},
	} {
		if got := get(tc.path, tc.tok); got != tc.want {
			t.Errorf("%s: code = %d, want %d", tc.path, got, tc.want)
		}
	}
}

// X-Forwarded-For from an untrusted peer is replaced; from a trusted proxy it
// is kept and extended, and its client address keys the rate limit.
func TestXForwardedFor(t *testing.T) {
	var got []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("X-Forwarded-For")
	}))
	defer backend.Close()
	trusted, _ := config.ParseTrusted([]string{"127.0.0.1"})
	cfg := &config.Config{
		Pools:   map[string]config.Pool{"p": {Backends: []string{backend.URL}}},
		Routes:  []config.Route{{Name: "r", PathPrefix: "/", Pool: "p", Auth: config.Auth{Type: "none"}, RateLimit: &config.RateLimit{Rate: 0.001, Burst: 1}}},
		Trusted: trusted,
	}
	srv, err := NewServer(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	do := func(remote, fwd string) int {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = remote
		if fwd != "" {
			req.Header.Set("X-Forwarded-For", fwd)
		}
		rec := httptest.NewRecorder()
		got = nil
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := do("198.51.100.1:1", "6.6.6.6"); code != 200 || len(got) != 1 || got[0] != "198.51.100.1" {
		t.Errorf("untrusted peer: code %d, backend saw %q, want only the peer", code, got)
	}
	if code := do("127.0.0.1:1", "203.0.113.9"); code != 200 || len(got) != 1 || got[0] != "203.0.113.9, 127.0.0.1" {
		t.Errorf("trusted peer: code %d, backend saw %q", code, got)
	}
	// The same client behind the trusted proxy is now out of tokens, even from
	// another proxy port; another client behind it is not.
	if code := do("127.0.0.1:2", "203.0.113.9"); code != 429 {
		t.Errorf("same forwarded client: code %d, want 429", code)
	}
	if code := do("127.0.0.1:2", "203.0.113.10"); code != 200 {
		t.Errorf("other forwarded client: code %d, want 200", code)
	}
	// An untrusted peer cannot dodge the limit by changing the header.
	if code := do("198.51.100.1:2", "1.1.1.1"); code != 429 {
		t.Errorf("spoofed header from untrusted peer: code %d, want 429", code)
	}
}
