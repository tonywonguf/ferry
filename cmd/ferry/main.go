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

func main() {
	path := flag.String("config", "ferry.json", "path to the JSON config file")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rel, err := NewReloader(ctx, func() (*config.Config, error) { return config.Load(*path) })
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
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatal(err)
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
		TLSConfig:         rel.TLSConfig(),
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
