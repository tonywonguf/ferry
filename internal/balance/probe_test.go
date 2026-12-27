package balance

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/tonywonguf/ferry/internal/config"
)

func TestGRPCProbeAnswers(t *testing.T) {
	var code int
	var body, trailer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(code)
		io.WriteString(w, body)
		w.Header().Set("Grpc-Status", trailer)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/base?q=1")
	probe := NewProbe(config.CheckGRPC, srv.Client(), "/")
	for _, tc := range []struct {
		code          int
		body, trailer string
		want          string
	}{
		{200, "\x00\x00\x00\x00\x02\x08\x01", "0", ""},
		{200, "\x00\x00\x00\x00\x04\x08\x01\x10\x05", "0", ""}, // an unknown field after it
		{200, "\x00\x00\x00\x00\x02\x08\x03", "0", "health status 3"},
		{200, "", "12", `grpc-status "12"`},
		{200, "\x00\x00\x00\x00\x00", "0", "no health status"}, // status 0, UNKNOWN
		{200, "\x01\x00\x00\x00\x02\x08\x01", "0", "no health status"},
		{200, "\x00\x00\x00\x00\x02\x10\x01", "0", "no health status"},
		{500, "\x00\x00\x00\x00\x02\x08\x01", "0", "http status 500"},
	} {
		code, body, trailer = tc.code, tc.body, tc.trailer
		err := probe(context.Background(), &Backend{URL: u})
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%d %q: error %v, want %q", tc.code, tc.body, err, tc.want)
		}
	}
}

func TestHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"http://a": "a:http", "https://a": "a:https", "http://a:8080": "a:8080", "http://[::1]:80": "[::1]:80", "http://[::1]": "[::1]:http",
	} {
		u, _ := url.Parse(in)
		if got := hostPort(u); got != want {
			t.Errorf("hostPort(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestHTTPProbe(t *testing.T) {
	status := http.StatusOK
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/healthz" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/ignored?x=1")
	b := &Backend{URL: u}
	probe := HTTPProbe(srv.Client(), "/healthz")
	if err := probe(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	status = 503
	mu.Unlock()
	if err := probe(context.Background(), b); err == nil {
		t.Fatal("503 must fail")
	}
	if err := HTTPProbe(srv.Client(), "/other")(context.Background(), b); err == nil {
		t.Fatal("404 must fail")
	}
	srv.Close()
	if err := probe(context.Background(), b); err == nil {
		t.Fatal("closed server must fail")
	}
}
