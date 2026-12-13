// Package router selects a route by host and longest path prefix.
package router

import (
	"net"
	"strings"

	"github.com/tonywonguf/ferry/internal/config"
)

// Router matches requests to routes.
type Router struct {
	routes []config.Route
}

// New returns a router over routes. Order breaks final ties (first wins).
func New(routes []config.Route) *Router {
	return &Router{routes: append([]config.Route(nil), routes...)}
}

// Match returns the route for host and path, or nil. A route with an empty host
// matches any host. Path prefixes match on segment boundaries (see
// PrefixMatch). The longest matching path prefix wins; on equal length a route with
// an exact host beats a wildcard host, then the first declared route wins.
func (r *Router) Match(host, path string) *config.Route {
	host = normalizeHost(host)
	var best *config.Route
	for i := range r.routes {
		c := &r.routes[i]
		if c.Host != "" && c.Host != host {
			continue
		}
		if !PrefixMatch(path, c.PathPrefix) {
			continue
		}
		if best == nil || len(c.PathPrefix) > len(best.PathPrefix) ||
			(len(c.PathPrefix) == len(best.PathPrefix) && best.Host == "" && c.Host != "") {
			best = c
		}
	}
	return best
}

// PrefixMatch reports whether prefix matches path on a segment boundary.
// "/api" matches "/api" and "/api/x" but not "/apix". A prefix that ends in
// "/" (such as "/" or "/api/") matches every path that starts with it.
func PrefixMatch(path, prefix string) bool {
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	if len(path) == len(prefix) || strings.HasSuffix(prefix, "/") {
		return true
	}
	return path[len(prefix)] == '/'
}

func normalizeHost(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
