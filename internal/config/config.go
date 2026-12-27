// Package config loads and validates the ferry JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

// Duration is a time.Duration that reads from a JSON string such as "2s".
type Duration time.Duration

// UnmarshalJSON parses a quoted Go duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`duration must be a string like "2s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("bad duration %q: %v", s, err)
	}
	*d = Duration(v)
	return nil
}

// Strategy names for pools.
const (
	RoundRobin    = "round_robin"
	LeastRequests = "least_requests"
	PeakEWMA      = "peak_ewma"
)

// Config is the top-level configuration.
type Config struct {
	Listen string `json:"listen"`
	// AdminListen serves /metrics. Empty means that nothing serves it. The page
	// names every backend, so this address must not be public.
	AdminListen string `json:"admin_listen"`
	// TLS enables TLS termination (and optional mTLS) on the listener.
	TLS *TLS `json:"tls"`
	// H2C serves unencrypted HTTP/2 (prior knowledge) next to HTTP/1.1 on a
	// plain listener. It cannot be combined with TLS.
	H2C    bool            `json:"h2c"`
	Health Health          `json:"health"`
	Pools  map[string]Pool `json:"pools"`
	Routes []Route         `json:"routes"`
	// TrustedProxies lists the IP addresses or CIDR ranges of proxies in
	// front of ferry. Only when the direct peer is in this list does ferry
	// keep the incoming X-Forwarded-For header and take the client address
	// from it. The default (empty) ignores X-Forwarded-For from clients.
	TrustedProxies []string `json:"trusted_proxies"`
	// Trusted is TrustedProxies parsed by Parse.
	Trusted []netip.Prefix `json:"-"`
}

// TLS holds the listener certificate and the optional client CA for mTLS.
type TLS struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	// ClientCAFile, when set, requires and verifies a client certificate.
	ClientCAFile string `json:"client_ca_file"`
}

// Backend protocols for a pool.
const (
	ProtoHTTP1 = "http1" // HTTP/1.1 (default), over http or https
	ProtoH2C   = "h2c"   // HTTP/2 with prior knowledge over http
	ProtoH2    = "h2"    // HTTP/2 over TLS (https)
)

// Kinds of health checks for a pool.
const (
	CheckHTTP = "http" // GET health.path, 2xx is healthy (default)
	CheckGRPC = "grpc" // the standard grpc.health.v1.Health/Check call
	CheckTCP  = "tcp"  // only open a connection
)

// Health configures active health checks.
type Health struct {
	Interval  Duration `json:"interval"`
	Timeout   Duration `json:"timeout"`
	Path      string   `json:"path"`
	DownAfter int      `json:"down_after"`
	UpAfter   int      `json:"up_after"`
}

// Pool is a named group of backends.
type Pool struct {
	Strategy string   `json:"strategy"`
	Backends []string `json:"backends"`
	// MaxInflight limits the requests that one backend works on at the same
	// time. A request that gets no slot in 100 ms (5 ms in an overload) gets a
	// 503. The right value is the number of workers of the backend. 0 is no limit.
	MaxInflight int `json:"max_inflight"`
	// Protocol is "http1" (default), "h2c" (http backends) or "h2" (https backends).
	Protocol string `json:"protocol"`
	// HealthCheck is "http" (default), "grpc" (needs protocol h2c or h2) or "tcp".
	HealthCheck string `json:"health_check"`
	// ConnectTimeout is the time for a new connection to a backend (default 1s).
	ConnectTimeout Duration `json:"connect_timeout"`
	// ResponseTimeout is the time from the end of the request to the response
	// header (default 30s for http1). For h2c and h2 the default is no limit,
	// because a gRPC stream can send its header late.
	ResponseTimeout Duration `json:"response_timeout"`
	// TLSCAFile verifies https backends; empty means the system roots.
	TLSCAFile string `json:"tls_ca_file"`
	// TLSServerName overrides the name used to verify https backends.
	TLSServerName string `json:"tls_server_name"`
}

// Route maps a host and path prefix to a pool.
type Route struct {
	Name       string     `json:"name"`
	Host       string     `json:"host"`
	PathPrefix string     `json:"path_prefix"`
	Pool       string     `json:"pool"`
	RateLimit  *RateLimit `json:"rate_limit"`
	Auth       Auth       `json:"auth"`
}

// RateLimit is a token bucket: Rate tokens per second, up to Burst.
type RateLimit struct {
	Rate  float64 `json:"rate"`
	Burst int     `json:"burst"`
}

// Auth selects the auth mode of a route: "none" (default) or "jwt".
type Auth struct {
	Type      string `json:"type"`
	SecretEnv string `json:"secret_env"`
	// RequireExp rejects tokens without an exp claim. Nil means true.
	RequireExp *bool `json:"require_exp"`
	// Secret is read from the environment variable SecretEnv by Parse.
	Secret []byte `json:"-"`
}

// ExpRequired reports whether tokens must carry an exp claim (default true).
func (a Auth) ExpRequired() bool { return a.RequireExp == nil || *a.RequireExp }

// ParseTrusted parses IP addresses and CIDR ranges. A bare address becomes a
// single-address range. IPv4-mapped IPv6 forms are unmapped.
func ParseTrusted(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		s = strings.TrimSpace(s)
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Addr().Is4In6() {
				if p.Bits() < 96 {
					return nil, fmt.Errorf("trusted_proxies: %q: mapped prefix shorter than /96", s)
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("trusted_proxies: %q is not an IP address or CIDR range", s)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// Load reads and validates the file at path, reading secrets from the process environment.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data, os.Getenv)
}

// Parse decodes and validates a configuration. getenv resolves JWT secrets.
func Parse(data []byte, getenv func(string) string) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	if dec.More() {
		return nil, errors.New("config: trailing data after JSON object")
	}
	if err := c.validate(getenv); err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	return &c, nil
}

func (c *Config) validate(getenv func(string) string) error {
	if strings.TrimSpace(c.Listen) == "" {
		return errors.New("listen is required")
	}
	if c.TLS != nil {
		if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
			return errors.New("tls: cert_file and key_file are required")
		}
		if c.H2C {
			return errors.New("h2c cannot be combined with tls (tls already serves HTTP/2)")
		}
	}
	tp, err := ParseTrusted(c.TrustedProxies)
	if err != nil {
		return err
	}
	c.Trusted = tp
	h := &c.Health
	if h.Interval == 0 {
		h.Interval = Duration(2 * time.Second)
	}
	if h.Timeout == 0 {
		h.Timeout = Duration(time.Second)
	}
	if h.Path == "" {
		h.Path = "/"
	}
	if h.DownAfter == 0 {
		h.DownAfter = 3
	}
	if h.UpAfter == 0 {
		h.UpAfter = 2
	}
	if h.Interval < 0 || h.Timeout < 0 || h.DownAfter < 0 || h.UpAfter < 0 || !strings.HasPrefix(h.Path, "/") {
		return errors.New("health: interval, timeout, down_after and up_after must be positive and path must start with /")
	}
	if len(c.Pools) == 0 {
		return errors.New("at least one pool is required")
	}
	for name, p := range c.Pools {
		if name == "" {
			return errors.New("pool name must not be empty")
		}
		switch p.Strategy {
		case "":
			p.Strategy = RoundRobin
			c.Pools[name] = p
		case RoundRobin, LeastRequests, PeakEWMA:
		default:
			return fmt.Errorf("pool %q: unknown strategy %q", name, p.Strategy)
		}
		switch p.Protocol {
		case "":
			p.Protocol = ProtoHTTP1
			c.Pools[name] = p
		case ProtoHTTP1, ProtoH2C, ProtoH2:
		default:
			return fmt.Errorf("pool %q: unknown protocol %q", name, p.Protocol)
		}
		switch p.HealthCheck {
		case "":
			p.HealthCheck = CheckHTTP
			c.Pools[name] = p
		case CheckHTTP, CheckTCP:
		case CheckGRPC:
			if p.Protocol == ProtoHTTP1 {
				return fmt.Errorf("pool %q: health_check grpc needs protocol h2c or h2", name)
			}
		default:
			return fmt.Errorf("pool %q: unknown health_check %q", name, p.HealthCheck)
		}
		if p.MaxInflight < 0 {
			return fmt.Errorf("pool %q: max_inflight must not be negative", name)
		}
		if p.ConnectTimeout < 0 || p.ResponseTimeout < 0 {
			return fmt.Errorf("pool %q: connect_timeout and response_timeout must be positive", name)
		}
		if p.ConnectTimeout == 0 {
			p.ConnectTimeout = Duration(time.Second)
		}
		if p.ResponseTimeout == 0 && p.Protocol == ProtoHTTP1 {
			p.ResponseTimeout = Duration(30 * time.Second)
		}
		c.Pools[name] = p
		if len(p.Backends) == 0 {
			return fmt.Errorf("pool %q: no backends", name)
		}
		for _, b := range p.Backends {
			u, err := url.Parse(b)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("pool %q: backend %q must be an http or https URL with a host", name, b)
			}
			if p.Protocol == ProtoH2C && u.Scheme != "http" {
				return fmt.Errorf("pool %q: protocol h2c needs http backends, got %q", name, b)
			}
			if p.Protocol == ProtoH2 && u.Scheme != "https" {
				return fmt.Errorf("pool %q: protocol h2 needs https backends, got %q", name, b)
			}
		}
	}
	if len(c.Routes) == 0 {
		return errors.New("at least one route is required")
	}
	seen := map[string]bool{}
	for i := range c.Routes {
		r := &c.Routes[i]
		if r.Name == "" {
			return fmt.Errorf("route %d: name is required", i)
		}
		if seen[r.Name] {
			return fmt.Errorf("route %q: duplicate name", r.Name)
		}
		seen[r.Name] = true
		if !strings.HasPrefix(r.PathPrefix, "/") {
			return fmt.Errorf("route %q: path_prefix must start with /", r.Name)
		}
		r.Host = strings.ToLower(strings.TrimSuffix(r.Host, "."))
		if _, ok := c.Pools[r.Pool]; !ok {
			return fmt.Errorf("route %q: unknown pool %q", r.Name, r.Pool)
		}
		if rl := r.RateLimit; rl != nil {
			if !(rl.Rate > 0) || rl.Burst < 1 {
				return fmt.Errorf("route %q: rate_limit needs rate > 0 and burst >= 1", r.Name)
			}
		}
		switch r.Auth.Type {
		case "", "none":
			r.Auth.Type = "none"
			if r.Auth.RequireExp != nil {
				return fmt.Errorf("route %q: require_exp needs auth type jwt", r.Name)
			}
		case "jwt":
			if r.Auth.RequireExp == nil {
				t := true
				r.Auth.RequireExp = &t
			}
			if r.Auth.SecretEnv == "" {
				return fmt.Errorf("route %q: jwt auth needs secret_env", r.Name)
			}
			s := getenv(r.Auth.SecretEnv)
			if s == "" {
				return fmt.Errorf("route %q: environment variable %s is empty or unset", r.Name, r.Auth.SecretEnv)
			}
			r.Auth.Secret = []byte(s)
		default:
			return fmt.Errorf("route %q: unknown auth type %q", r.Name, r.Auth.Type)
		}
	}
	return nil
}
