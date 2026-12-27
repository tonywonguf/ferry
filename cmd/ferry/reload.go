package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/tlsconf"
)

type generation struct {
	cfg *config.Config
	srv *Server
}

// Reloader serves requests with the current Server and swaps it atomically.
// A request that already loaded the old Server keeps its route. Pools, with
// the health of their backends, rate limiters and connections to the backends
// survive a reload when their settings did not change. Listener addresses, TLS
// on or off, client-CA on or off and h2c need a restart. Route, pool, limit
// and auth changes apply, and so do new certificate and CA file contents.
type Reloader struct {
	load   func() (*config.Config, error)
	parent context.Context

	mu  sync.Mutex // serializes reloads
	cur atomic.Pointer[generation]
	tls atomic.Pointer[tls.Config]

	active sync.WaitGroup // handlers that run, WebSocket tunnels included
}

// NewReloader loads the first config and starts its health checks.
func NewReloader(ctx context.Context, load func() (*config.Config, error)) (*Reloader, error) {
	cfg, err := load()
	if err != nil {
		return nil, err
	}
	r := &Reloader{load: load, parent: ctx}
	if err := r.install(cfg, nil); err != nil {
		return nil, err
	}
	return r, nil
}

// install builds everything that can fail, and then swaps cfg in.
func (r *Reloader) install(cfg *config.Config, old *Server) error {
	srv, err := NewServer(cfg, nil, old)
	if err != nil {
		return err
	}
	if cfg.TLS != nil {
		tc, err := tlsconf.Server(cfg.TLS)
		if err != nil {
			return err
		}
		r.tls.Store(tc)
	}
	srv.Start(r.parent, old)
	r.cur.Store(&generation{cfg: cfg, srv: srv})
	return nil
}

// Reload loads the config again. On any error the old config stays active.
func (r *Reloader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, err := r.load()
	if err != nil {
		return err
	}
	gen := r.cur.Load()
	cur := gen.cfg
	if (cfg.TLS == nil) != (cur.TLS == nil) {
		return errors.New("reload: enabling or disabling tls needs a restart")
	}
	if cfg.TLS != nil && (cfg.TLS.ClientCAFile == "") != (cur.TLS.ClientCAFile == "") {
		return errors.New("reload: enabling or disabling mTLS needs a restart")
	}
	if err := r.install(cfg, gen.srv); err != nil {
		return err
	}
	if cur.Listen != cfg.Listen || cur.AdminListen != cfg.AdminListen || cur.H2C != cfg.H2C {
		log.Printf("reload: listen, admin_listen and h2c changes need a restart; still serving on %s", cur.Listen)
	}
	return nil
}

// ServeHTTP implements http.Handler.
func (r *Reloader) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.active.Add(1)
	defer r.active.Done()
	r.cur.Load().srv.ServeHTTP(w, req)
}

// Admin returns the handler of the admin listener.
func (r *Reloader) Admin() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, req *http.Request) {
		r.cur.Load().srv.ServeMetrics(w, req)
	})
	return mux
}

// Config returns the active config.
func (r *Reloader) Config() *config.Config { return r.cur.Load().cfg }

// TLSConfig returns a listener TLS config that always uses the newest
// certificates, or nil when TLS is off.
func (r *Reloader) TLSConfig() *tls.Config {
	if r.tls.Load() == nil {
		return nil
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return r.tls.Load(), nil
		},
	}
}
