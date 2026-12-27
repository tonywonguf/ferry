// Command ferry is an L7 edge proxy.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tonywonguf/ferry/internal/config"
)

// drainTimeout is the time that open requests get after SIGTERM.
const drainTimeout = 10 * time.Second

func main() {
	path := flag.String("config", "ferry.json", "path to the JSON config file")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tuneGC()
	rel, err := NewReloader(context.Background(), func() (*config.Config, error) { return config.Load(*path) })
	if err != nil {
		log.Fatal(err)
	}
	cfg := rel.Config()

	hs := newHTTPServer(rel)

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-hup:
				if err := rel.Reload(); err != nil {
					log.Printf("reload failed, keeping the old config: %v", err)
				} else {
					log.Printf("reload ok")
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	drained := make(chan error, 1)
	go func() {
		<-ctx.Done()
		stop() // a second signal ends the process at once
		log.Printf("stopping: waiting up to %v for open requests", drainTimeout)
		sctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		drained <- drain(sctx, hs, rel)
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.AdminListen != "" {
		al, err := net.Listen("tcp", cfg.AdminListen)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("metrics on %s", al.Addr())
		go (&http.Server{Handler: rel.Admin(), ReadTimeout: 10 * time.Second}).Serve(al)
	}
	// The real address (not cfg.Listen) so that ":0" in tests shows the port.
	log.Printf("ferry listening on %s (tls=%v h2c=%v)", ln.Addr(), hs.TLSConfig != nil, cfg.H2C)
	if hs.TLSConfig != nil {
		err = hs.ServeTLS(ln, "", "")
	} else {
		err = hs.Serve(ln)
	}
	if err != http.ErrServerClosed {
		log.Fatal(err)
	}
	// Serve returns as soon as the shutdown starts, so main must wait.
	if err := <-drained; err != nil {
		log.Fatalf("stopped with open requests: %v", err)
	}
}

// drain closes the listener and waits until the open requests are finished.
// Shutdown does not wait for WebSockets, but their handlers run until the end
// of the tunnel, so drain also waits for all handlers.
func drain(ctx context.Context, hs *http.Server, rel *Reloader) error {
	if err := hs.Shutdown(ctx); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { rel.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// newHTTPServer builds the listener server: HTTP/1.1 always, HTTP/2 over TLS
// when TLS is on, and h2c when it is configured on a plain listener.
func newHTTPServer(rel *Reloader) *http.Server {
	cfg := rel.Config()
	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           rel,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    64 << 10,
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: 100,
			SendPingTimeout:      30 * time.Second, // finds clients that are gone
			WriteByteTimeout:     30 * time.Second, // and clients that do not read
		},
		TLSConfig: rel.TLSConfig(),
	}
	var p http.Protocols
	p.SetHTTP1(true)
	if hs.TLSConfig != nil {
		p.SetHTTP2(true)
	} else if cfg.H2C {
		p.SetUnencryptedHTTP2(true)
	}
	hs.Protocols = &p
	return hs
}
