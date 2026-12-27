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
		"GET http://a%FF/ HTTP/1.1\r\nHost: a\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nTrailer: X Y\r\n\r\n0\r\n\r\n",
		"GET /reset HTTP/1.1\r\nHost: a\r\n\r\n",
	} {
		f.Add([]byte(s))
	}
	log.SetOutput(io.Discard)
	be := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reset" && r.ProtoMajor == 2 {
			panic(http.ErrAbortHandler) // ends one call, and not the connection
		}
		io.Copy(w, r.Body)
	}))
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	be.Config.Protocols = &protocols
	be.Start()
	f.Cleanup(be.Close)
	var servers []*Server
	var fronts []*httptest.Server
	for _, protocol := range []string{"http1", "h2c"} {
		srv, err := NewServer(&config.Config{
			Pools:  map[string]config.Pool{"p": {Backends: []string{be.URL}, Protocol: protocol}},
			Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p"}},
		}, nil, nil)
		if err != nil {
			f.Fatal(err)
		}
		front := httptest.NewServer(srv)
		f.Cleanup(front.Close)
		servers, fronts = append(servers, srv), append(fronts, front)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		for i, srv := range servers {
			for range 5 {
				c, err := net.Dial("tcp", fronts[i].Listener.Addr().String())
				if err != nil {
					t.Skip(err)
				}
				// The client stays until the answer begins, or ferry would blame
				// the client that left. Half a request gets no answer.
				c.Write(raw)
				c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
				c.Read(make([]byte, 1))
				c.Close()
			}
			if backends, _ := srv.pools["p"].pool.Status(); !backends[0].Up {
				t.Fatalf("%q took the backend down", raw)
			}
		}
	})
}
