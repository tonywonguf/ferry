package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tonywonguf/ferry/internal/auth"
	"github.com/tonywonguf/ferry/internal/balance"
	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/metrics"
	"github.com/tonywonguf/ferry/internal/ratelimit"
	"github.com/tonywonguf/ferry/internal/router"
	"github.com/tonywonguf/ferry/internal/tlsconf"
	"github.com/tonywonguf/ferry/internal/xff"
)

const jwtLeeway = 5 * time.Second

// proxyPair holds the proxy for ordinary requests and the unbuffered one for gRPC.
type proxyPair struct {
	plain, grpc *httputil.ReverseProxy
}

type poolState struct {
	pool      *balance.Pool
	proxies   map[*balance.Backend]proxyPair
	transport *http.Transport
	probe     *http.Client
	check     string // kind of health check
}

type routeState struct {
	route   config.Route
	pool    *poolState
	limiter *ratelimit.Limiter
}

// Server is the ferry request handler.
type Server struct {
	Pools   map[string]*balance.Pool
	Metrics *metrics.Registry

	health  config.Health
	trusted []netip.Prefix
	pools   map[string]*poolState
	router  *router.Router
	routes  map[string]*routeState
	now     func() time.Time
}

// StartHealth starts the active health checkers of every pool. They stop when
// ctx ends.
func (s *Server) StartHealth(ctx context.Context) {
	hc := s.health
	for name, ps := range s.pools {
		ck := balance.NewChecker(ps.pool, balance.NewProbe(ps.check, ps.probe, hc.Path), hc.DownAfter, hc.UpAfter, time.Duration(hc.Timeout))
		ck.OnChange = func(b *balance.Backend, healthy bool, err error) {
			if healthy {
				log.Printf("health: pool %s backend %s is up", name, b.URL)
			} else {
				log.Printf("health: pool %s backend %s is down: %v", name, b.URL, err)
			}
		}
		go func() {
			t := time.NewTicker(time.Duration(hc.Interval))
			defer t.Stop()
			ck.Run(ctx, t.C)
		}()
	}
}

// CloseIdle closes idle backend connections. Call it after the server is replaced.
func (s *Server) CloseIdle() {
	for _, ps := range s.pools {
		ps.transport.CloseIdleConnections()
	}
}

// NewServer wires a Server from cfg. now is the clock (nil means time.Now).
func NewServer(cfg *config.Config, now func() time.Time) (*Server, error) {
	if now == nil {
		now = time.Now
	}
	rt, err := router.New(cfg.Routes)
	if err != nil {
		return nil, err
	}
	s := &Server{
		Pools:   map[string]*balance.Pool{},
		Metrics: metrics.New(),
		health:  cfg.Health,
		trusted: cfg.Trusted,
		router:  rt,
		routes:  map[string]*routeState{},
		now:     now,
	}
	pools := map[string]*poolState{}
	s.pools = pools
	for name, pc := range cfg.Pools {
		tr, err := newTransport(pc)
		if err != nil {
			return nil, fmt.Errorf("pool %q: %v", name, err)
		}
		ps := &poolState{
			proxies:   map[*balance.Backend]proxyPair{},
			transport: tr,
			check:     pc.HealthCheck,
			probe:     &http.Client{Transport: tr, Timeout: time.Duration(cfg.Health.Timeout)},
		}
		var bs []*balance.Backend
		for _, raw := range pc.Backends {
			u, err := url.Parse(raw)
			if err != nil {
				return nil, err
			}
			b := balance.NewBackend(u)
			bs = append(bs, b)
			ps.proxies[b] = proxyPair{plain: newProxy(u, tr, 0, cfg.Trusted), grpc: newProxy(u, tr, -1, cfg.Trusted)}
		}
		ps.pool = balance.NewPool(pc.Strategy, bs)
		pools[name] = ps
		s.Pools[name] = ps.pool
	}
	for _, r := range cfg.Routes {
		rs := &routeState{route: r, pool: pools[r.Pool]}
		if r.RateLimit != nil {
			rs.limiter = ratelimit.New(r.RateLimit.Rate, r.RateLimit.Burst, now)
		}
		s.routes[r.Name] = rs
	}
	return s, nil
}

// newProxy builds a reverse proxy to target. X-Forwarded-For: the incoming
// header is kept only when the direct peer is in trusted; then the peer
// address is appended. For other peers the header is replaced by the peer
// address. X-Forwarded-Host and X-Forwarded-Proto always describe the request
// that ferry received.
func newProxy(target *url.URL, tr http.RoundTripper, flush time.Duration, trusted []netip.Prefix) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: flush,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			// The library cuts the parts of a query that it cannot parse. ferry
			// does not use the query, so the backend gets what the client wrote.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			if up := pr.Out.Header.Get("Upgrade"); up != "" && !strings.EqualFold(up, "websocket") {
				pr.Out.Header.Del("Upgrade")
				pr.Out.Header.Del("Connection")
			}
			dropAliases(pr.Out.Header)
			if prior := pr.In.Header["X-Forwarded-For"]; len(prior) > 0 && xff.PeerTrusted(pr.In.RemoteAddr, trusted) {
				pr.Out.Header["X-Forwarded-For"] = append([]string(nil), prior...)
			}
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if sw, ok := w.(*statusWriter); ok && sw.wrote {
				return
			}
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// dropAliases removes the headers that tell a backend another path or another
// client than ferry has seen. Some frameworks take the path from X-Original-URL
// or X-Rewrite-URL. A CGI or WSGI backend reads X_Forwarded_For as
// X-Forwarded-For. ferry sets the real X-Forwarded headers after this.
func dropAliases(h http.Header) {
	for name := range h {
		if name[0] != 'X' {
			continue
		}
		switch strings.ToLower(strings.ReplaceAll(name, "_", "-")) {
		case "x-original-url", "x-rewrite-url", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto":
			delete(h, name)
		}
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote && code >= 200 { // a 1xx answer is not the final one
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

// Hijack notes that a tunnel starts. The reverse proxy writes the 101 itself.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status, w.wrote = http.StatusSwitchingProtocols, true
	}
	return c, rw, err
}

// Unwrap lets http.ResponseController reach Flush and other optional methods.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ServeMetrics writes the metrics page of the admin listener.
func (s *Server) ServeMetrics(w http.ResponseWriter, r *http.Request) {
	s.Metrics.ServeHTTP(w, r)
	s.writeBackendUp(w)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	start := s.now()
	route, err := s.router.Match(r.Host, r.URL)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		s.Metrics.Observe("unmatched", http.StatusBadRequest, s.now().Sub(start))
		return
	}
	if route == nil {
		http.NotFound(rw, r)
		s.Metrics.Observe("unmatched", http.StatusNotFound, s.now().Sub(start))
		return
	}
	w := &statusWriter{ResponseWriter: rw, status: http.StatusOK}
	// Deferred, because the reverse proxy panics when an answer breaks midway.
	defer func() { s.Metrics.Observe(route.Name, w.status, s.now().Sub(start)) }()
	s.serve(w, r, s.routes[route.Name])
}

func (s *Server) serve(w *statusWriter, r *http.Request, rs *routeState) {
	subject := ""
	if rs.route.Auth.Type == "jwt" {
		tok, ok := bearer(r)
		var claims *auth.Claims
		var err error
		if ok {
			pol := auth.Policy{Leeway: jwtLeeway, RequireExp: rs.route.Auth.ExpRequired()}
			claims, err = pol.Verify(tok, rs.route.Auth.Secret, s.now())
		} else {
			err = errors.New("missing bearer token")
		}
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		subject = "sub:" + claims.Subject
	}
	if cert := tlsconf.Subject(r.TLS); cert != "" {
		subject = "cert:" + cert // a verified client certificate wins as the limit key
	}
	if rs.limiter != nil {
		key := subject
		if key == "" {
			key = "ip:" + xff.ClientKey(r.RemoteAddr, r.Header["X-Forwarded-For"], s.trusted)
		}
		if ok, wait := rs.limiter.Allow(key); !ok {
			secs := int(math.Ceil(wait.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
	}
	b, release, ok := rs.pool.pool.Pick()
	if !ok {
		http.Error(w, "no healthy backend", http.StatusBadGateway)
		return
	}
	defer release()
	pp := rs.pool.proxies[b]
	if isGRPC(r) {
		pp.grpc.ServeHTTP(w, r)
		return
	}
	pp.plain.ServeHTTP(w, r)
}

// writeBackendUp renders the health state of every backend as the gauge
// ferry_backend_up (1 healthy, 0 marked down by the health checker).
func (s *Server) writeBackendUp(w io.Writer) {
	names := make([]string, 0, len(s.pools))
	for n := range s.pools {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# HELP ferry_backend_up Backend health: 1 healthy, 0 marked down.\n")
	b.WriteString("# TYPE ferry_backend_up gauge\n")
	for _, n := range names {
		for _, be := range s.pools[n].pool.Backends() {
			up := 0
			if be.Healthy() {
				up = 1
			}
			fmt.Fprintf(&b, "ferry_backend_up{pool=%q,backend=%q} %d\n", n, be.URL.String(), up)
		}
	}
	io.WriteString(w, b.String())
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const p = "bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", false
	}
	return strings.TrimSpace(h[len(p):]), true
}

// isGRPC reports whether the request is a gRPC call (content-type application/grpc, +proto, +json ...).
func isGRPC(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	const p = "application/grpc"
	if len(ct) < len(p) || !strings.EqualFold(ct[:len(p)], p) {
		return false
	}
	rest := ct[len(p):]
	return rest == "" || rest[0] == '+' || rest[0] == ';'
}
