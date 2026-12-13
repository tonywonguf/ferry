package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

// A gRPC-shaped exchange: h2c client, ferry with h2c, h2c backend that streams
// one message, waits for the client, then sends a second message and trailers.
func TestGRPCPassThrough(t *testing.T) {
	gotFirst := make(chan struct{})
	var seen struct {
		proto int
		ct    string
		te    string
		body  string
	}
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen.proto, seen.ct, seen.te, seen.body = r.ProtoMajor, r.Header.Get("Content-Type"), r.Header.Get("Te"), string(b)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.Write([]byte("msg1"))
		w.(http.Flusher).Flush()
		select {
		case <-gotFirst:
		case <-time.After(3 * time.Second):
			w.Header().Set("Grpc-Status", "13")
			w.Header().Set("Grpc-Message", "response was buffered")
			return
		}
		w.Write([]byte("msg2"))
		w.Header().Set("Grpc-Status", "0")
		w.Header().Set("Grpc-Message", "ok")
	}))
	backend.Config.Protocols = &p
	backend.Start()
	defer backend.Close()

	cfg := baseCfg(backend.URL, nil)
	cfg.H2C = true
	cfg.Pools["p"] = config.Pool{Backends: []string{backend.URL}, Protocol: config.ProtoH2C}
	_, addr := startFerry(t, cfg)

	var cp http.Protocols
	cp.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: &cp}, Timeout: 10 * time.Second}
	req, _ := http.NewRequest("POST", "http://"+addr+"/pkg.Svc/Method", strings.NewReader("request-frame"))
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.Header.Set("TE", "trailers")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Errorf("client proto = %s", resp.Proto)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/grpc" {
		t.Errorf("response content-type = %q", ct)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "msg1" {
		t.Fatalf("first message = %q, %v", buf, err)
	}
	close(gotFirst) // only reachable when ferry flushed msg1 before the backend finished
	rest, err := io.ReadAll(resp.Body)
	if err != nil || string(rest) != "msg2" {
		t.Fatalf("rest = %q, %v", rest, err)
	}
	if got := resp.Trailer.Get("Grpc-Status"); got != "0" {
		t.Errorf("grpc-status trailer = %q (message %q), want 0", got, resp.Trailer.Get("Grpc-Message"))
	}
	if got := resp.Trailer.Get("Grpc-Message"); got != "ok" {
		t.Errorf("grpc-message trailer = %q", got)
	}
	if seen.proto != 2 || seen.ct != "application/grpc+proto" || seen.te != "trailers" || seen.body != "request-frame" {
		t.Errorf("backend saw %+v", seen)
	}
}
