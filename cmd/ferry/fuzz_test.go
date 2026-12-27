package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

// FuzzClientCannotFailBackend sends raw bytes to ferry in front of a healthy
// backend. Whatever a client sends, the backend must stay up: five failures in
// a row would take it away from all other clients.
func FuzzClientCannotFailBackend(f *testing.F) {
	for _, s := range []string{
		"GET / HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: \xc3\xa9\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: xn--a\r\n\r\n",
		"GET http:///x HTTP/1.1\r\nHost: \r\n\r\n",
		"GET http://[::1%25x]:y/ HTTP/1.1\r\nHost: a\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n",
		"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc",
		"POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nTrailer: X\r\n\r\n1\r\na\r\n0\r\nX: \x01\r\n\r\n",
		"PUT / HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 1\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: a\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
		"CONNECT a:1 HTTP/1.1\r\nHost: a\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET /\x7f?\xff HTTP/1.1\r\nHost: a\r\nX: \xff\r\nTE: trailers\r\nConnection: X, Host\r\n\r\n",
		"M-SEARCH / HTTP/1.0\r\n\r\n",
	} {
		f.Add([]byte(s))
	}
	log.SetOutput(io.Discard)
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))
	f.Cleanup(be.Close)
	cfg := &config.Config{
		Pools:  map[string]config.Pool{"p": {Backends: []string{be.URL}}},
		Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p"}},
	}
	srv, err := NewServer(cfg, nil, nil)
	if err != nil {
		f.Fatal(err)
	}
	front := httptest.NewServer(srv)
	f.Cleanup(front.Close)
	f.Fuzz(func(t *testing.T, raw []byte) {
		for range 5 {
			c, err := net.Dial("tcp", front.Listener.Addr().String())
			if err != nil {
				t.Skip(err)
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			c.Write(raw)
			c.(*net.TCPConn).CloseWrite()
			io.Copy(io.Discard, c)
			c.Close()
		}
		if backends, _ := srv.pools["p"].pool.Status(); !backends[0].Up {
			t.Fatalf("%q took the backend down", raw)
		}
	})
}
