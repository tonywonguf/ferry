package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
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
	"github.com/tonywonguf/ferry/internal/upstream"
	"github.com/tonywonguf/ferry/internal/xff"
)

const jwtLeeway = 5 * time.Second

// poolState is a pool with its proxies. The pool itself lives as long as its
// name is in the configuration, so its state survives a reload.
type poolState struct {
	pool     *balance.Pool
	settings balance.Settings
	base     *http.Transport
	baseKey  string // the settings that base was built from
	proxy    *httputil.ReverseProxy
	grpc     *httputil.ReverseProxy // does not buffer
	stop     context.CancelFunc     // ends the health checks
}

type routeState struct {
	route   config.Route
	pool    *poolState
	limiter *ratelimit.Limiter
}

// Server is the ferry request handler for one configuration.
type Server struct {
	Metrics *metrics.Registry

	trusted []netip.Prefix
	pools   map[string]*poolState
	router  *router.Router
	routes  map[string]*routeState
	now     func() time.Time
}

// NewServer builds a Server from cfg. It takes the pools, the connections and
// the rate limiters that did not change from old, which can be nil. It does not
// change old: that happens in Start. now is the clock (nil means time.Now).
func NewServer(cfg *config.Config, now func() time.Time, old *Server) (*Server, error) {
	if now == nil {
		now = time.Now
	}
	if old == nil {
		old = &Server{Metrics: metrics.New()}
	}
	rt, err := router.New(cfg.Routes)
	if err != nil {
		return nil, err
	}
	s := &Server{
		Metrics: old.Metrics,
		trusted: cfg.Trusted,
		pools:   map[string]*poolState{},
		router:  rt,
		routes:  map[string]*routeState{},
		now:     now,
	}
	for name, pc := range cfg.Pools {
		ps, err := newPoolState(name, pc, cfg, old.pools[name])
		if err != nil {
			return nil, fmt.Errorf("pool %q: %v", name, err)
		}
		s.pools[name] = ps
	}
	for _, r := range cfg.Routes {
		rs := &routeState{route: r, pool: s.pools[r.Pool]}
		if r.RateLimit != nil {
			if was := old.routes[r.Name]; was != nil && was.limiter != nil && *was.route.RateLimit == *r.RateLimit {
				rs.limiter = was.limiter
			} else {
				rs.limiter = ratelimit.New(r.RateLimit.Rate, r.RateLimit.Burst, now)
			}
		}
		s.routes[r.Name] = rs
	}
	return s, nil
}

func newPoolState(name string, pc config.Pool, cfg *config.Config, old *poolState) (*poolState, error) {
	key, err := transportKey(pc)
	if err != nil {
		return nil, err
	}
	ps := &poolState{baseKey: key}
	if old != nil && old.baseKey != key {
		old = nil // requests of the old pool must not use a new backend with old connections
	}
	if old != nil {
		ps.base = old.base
	} else if ps.base, err = newTransport(pc); err != nil {
		return nil, err
	}
	hc := cfg.Health
	ps.settings = balance.Settings{
		Strategy:    pc.Strategy,
		MaxInflight: pc.MaxInflight,
		Check: balance.Check{
			Probe:     balance.NewProbe(pc.HealthCheck, &http.Client{Transport: ps.base}, hc.Path),
			Interval:  time.Duration(hc.Interval),
			Timeout:   time.Duration(hc.Timeout),
			DownAfter: hc.DownAfter,
			UpAfter:   hc.UpAfter,
		},
	}
	for _, raw := range pc.Backends {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		ps.settings.Backends = append(ps.settings.Backends, u)
	}
	if old != nil {
		ps.pool, ps.stop = old.pool, old.stop
	} else {
		ps.pool = balance.NewPool(ps.settings)
		ps.pool.OnChange = func(b *balance.Backend, up bool, err error) {
			if up {
				log.Printf("health: pool %s backend %s is up", name, b.URL)
			} else {
				log.Printf("health: pool %s backend %s is down: %v", name, b.URL, err)
			}
		}
	}
	tr := &upstream.Transport{Pool: ps.pool, Base: ps.base}
	ps.proxy, ps.grpc = newProxy(tr, 0, cfg.Trusted), newProxy(tr, -1, cfg.Trusted)
	return ps, nil
}

// Start gives the pools the new settings, starts the health checks of new
// pools, and ends what only old used. Nothing in it can fail.
func (s *Server) Start(ctx context.Context, old *Server) {
	if old == nil {
		old = &Server{}
	}
	for name, ps := range s.pools {
		if was := old.pools[name]; was != nil && was.pool == ps.pool {
			ps.pool.Update(ps.settings)
			continue
		}
		var cctx context.Context
		cctx, ps.stop = context.WithCancel(ctx)
		go ps.pool.RunChecks(cctx)
	}
	for name, was := range old.pools {
		if ps := s.pools[name]; ps == nil || ps.pool != was.pool {
			was.stop()
			was.base.CloseIdleConnections()
		}
	}
}

// newProxy builds a reverse proxy over tr. X-Forwarded-For: the incoming
// header is kept only when the direct peer is in trusted; then the peer
// address is appended. For other peers the header is replaced by the peer
// address. X-Forwarded-Host and X-Forwarded-Proto always describe the request
// that ferry received.
func newProxy(tr http.RoundTripper, flush time.Duration, trusted []netip.Prefix) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: flush,
		BufferPool:    &buffers,
		Rewrite: func(pr *httputil.ProxyRequest) {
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
		ErrorHandler: proxyError,
	}
}

// statusClientGone is the code in the metrics for a client that left before
// the answer. nginx uses the same number.
const statusClientGone = 499

func proxyError(w http.ResponseWriter, r *http.Request, err error) {
	sw := w.(*statusWriter)
	switch {
	case sw.wrote:
	case r.Context().Err() != nil:
		sw.status, sw.wrote = statusClientGone, true
	case err == upstream.ErrClient:
		http.Error(w, "bad request body", http.StatusBadRequest)
	case err == balance.ErrOverloaded:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
	case upstream.IsTimeout(err):
		http.Error(w, "the backend did not answer in time", http.StatusGatewayTimeout)
	default:
		http.Error(w, "bad gateway", http.StatusBadGateway)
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
	s.writePools(w)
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
	r, call := upstream.WithCall(r)
	defer call.End()
	if isGRPC(r) {
		rs.pool.grpc.ServeHTTP(w, r)
		return
	}
	rs.pool.proxy.ServeHTTP(w, r)
}

// writePools writes the state of the pools for the metrics page.
func (s *Server) writePools(w io.Writer) {
	var up, open, busy, latency, repeated, denied, waiting, refused strings.Builder
	for _, name := range slices.Sorted(maps.Keys(s.pools)) {
		backends, stats := s.pools[name].pool.Status()
		for _, b := range backends {
			n := 0
			if b.Up {
				n = 1
			}
			fmt.Fprintf(&up, "ferry_backend_up{pool=%q,backend=%q} %d\n", name, b.URL, n)
			fmt.Fprintf(&busy, "ferry_backend_inflight{pool=%q,backend=%q} %d\n", name, b.URL, b.Busy)
			if b.Latency > 0 {
				fmt.Fprintf(&latency, "ferry_backend_latency_seconds{pool=%q,backend=%q} %g\n", name, b.URL, b.Latency.Seconds())
			}
			fmt.Fprintf(&open, "ferry_backend_open_requests{pool=%q,backend=%q} %d\n", name, b.URL, b.Open)
		}
		fmt.Fprintf(&repeated, "ferry_retries_total{pool=%q} %d\n", name, stats.Repeated)
		fmt.Fprintf(&waiting, "ferry_waiting_requests{pool=%q} %d\n", name, stats.Waiting)
		fmt.Fprintf(&refused, "ferry_refused_total{pool=%q} %d\n", name, stats.Refused)
		fmt.Fprintf(&denied, "ferry_retries_denied_total{pool=%q} %d\n", name, stats.NoBudget)
	}
	page := func(name, kind, help string, lines *strings.Builder) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s", name, help, name, kind, lines)
	}
	page("ferry_backend_up", "gauge", "Backend health: 1 up, 0 marked down.", &up)
	page("ferry_backend_open_requests", "gauge", "Requests that use the backend.", &open)
	page("ferry_backend_inflight", "gauge", "Requests that wait for the response header. max_inflight limits them.", &busy)
	page("ferry_waiting_requests", "gauge", "Requests that wait for a backend with a free slot.", &waiting)
	page("ferry_refused_total", "counter", "Requests that got a 503, because all backends were full.", &refused)
	page("ferry_backend_latency_seconds", "gauge", "Average latency that peak_ewma uses.", &latency)
	page("ferry_retries_total", "counter", "Failed attempts that ferry repeated on another backend.", &repeated)
	page("ferry_retries_denied_total", "counter", "Failed attempts that ferry did not repeat, because the budget was empty.", &denied)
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
