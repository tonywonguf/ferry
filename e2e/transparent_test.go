package e2e

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// rawBackend answers each connection with the same bytes and closes it.
func rawBackend(t *testing.T, answer string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
					fmt.Fprint(c, answer)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// An informational answer is not the final one.
func TestEarlyHints(t *testing.T) {
	const hint = "HTTP/1.1 103 Early Hints\r\nLink: </a.css>\r\n\r\n"
	for _, tc := range []struct {
		name, answer string
		code         int
	}{
		{"then the answer", hint + "HTTP/1.1 201 Created\r\nContent-Length: 2\r\n\r\nok", 201},
		{"then nothing", hint, 502},
	} {
		f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{rawBackend(t, tc.answer)}, oneRoute))
		hints := 0
		req, _ := http.NewRequest("GET", f.url("/"), nil)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				if code == 103 && h.Get("Link") == "</a.css>" {
					hints++
				}
				return nil
			}}))
		resp, err := client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.code || hints != 1 {
			t.Errorf("103 %s: status %d and %d hints, want %d and 1", tc.name, resp.StatusCode, hints, tc.code)
		}
		if want := fmt.Sprintf(`ferry_requests_total{route="r",code="%d"} 1`, tc.code); !strings.Contains(f.metrics(t), want) {
			t.Errorf("103 %s: metrics do not have %s", tc.name, want)
		}
	}
}

// Only a WebSocket opens a tunnel. In every other tunnel the client could talk
// to the backend past the router, for example with "Upgrade: h2c".
func TestOnlyWebSocketUpgrades(t *testing.T) {
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(upgradeBackend(t))}, oneRoute))
	for _, proto := range []string{"h2c", "TLS/1.0", "h2c, websocket", "websocket, h2c", "websocketx"} {
		if _, br, code := openTunnel(t, f.addr, proto); code != 200 {
			t.Errorf("Upgrade: %s got status %d, want 200 without a tunnel", proto, code)
		} else if l, _ := br.Peek(25); string(l) != `no upgrade, connection ""` {
			t.Errorf("Upgrade: %s: the backend says %q", proto, l)
		}
	}
	for _, proto := range []string{"websocket", "WebSocket"} {
		c, br, code := openTunnel(t, f.addr, proto)
		if code != 101 {
			t.Errorf("Upgrade: %s got status %d, want 101", proto, code)
		} else if err := echo(c, br, "hi"); err != nil {
			t.Error(err)
		}
		c.Close()
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(f.metrics(t), `code="101"} 2`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the metrics do not count the two tunnels:\n%s", f.metrics(t))
		}
	}
}

// ferry does not ask for compression and does not undo it. A small compressed
// answer could otherwise cost ferry a large one.
func TestEncodingIsUntouched(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Asked", r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		z.Write(make([]byte, 1<<20))
		z.Close()
	}))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	c := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	code, body, h := get(t, c, f.url("/"), nil)
	if code != 200 || h.Get("X-Asked") != "" || h.Get("Content-Encoding") != "gzip" || len(body) > 10_000 {
		t.Errorf("status %d, backend saw Accept-Encoding %q, client got %q and %d bytes", code, h.Get("X-Asked"), h.Get("Content-Encoding"), len(body))
	}
}

// The backend gets the query as the client wrote it. The Go library removes
// the parts that it cannot parse.
func TestQueryIsUntouched(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.RequestURI) }))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	for _, target := range []string{"/x?a=1&b=2", "/x?b=1;c=2&a=3", "/x?q=100%&z=1", "/x?", "/x?&&=", "/x"} {
		c, err := net.Dial("tcp", f.addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n", target)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := io.ReadAll(resp.Body); string(got) != target {
			t.Errorf("the client asked for %s, the backend got %s", target, got)
		}
		c.Close()
	}
}

// An answer that breaks in the middle is also an answer in the metrics.
func TestBrokenAnswerIsCounted(t *testing.T) {
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{rawBackend(t, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nabc")}, oneRoute))
	if resp, err := client().Get(f.url("/")); err == nil {
		if b, err := io.ReadAll(resp.Body); err == nil {
			t.Errorf("the client got %q and no error", b)
		}
		resp.Body.Close()
	}
	if m := f.metrics(t); !strings.Contains(m, `ferry_requests_total{route="r",code="200"} 1`) {
		t.Errorf("the metrics do not count the answer:\n%s", m)
	}
}
