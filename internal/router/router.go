// Package router selects a route by host and longest path prefix.
package router

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/tonywonguf/ferry/internal/config"
)

// ErrAmbiguous means that a backend can read the path in another way than the
// router, and that the other reading belongs to another route.
var ErrAmbiguous = errors.New("ambiguous path")

// Router matches requests to routes.
type Router struct {
	routes []config.Route
	loose  []string // the loose reading of each path prefix
}

// New returns a router over routes. Order breaks final ties (first wins). Two
// prefixes that only the case, an escape or an empty segment tells apart are an
// error, because Match would refuse the requests for one of them.
func New(routes []config.Route) (*Router, error) {
	r := &Router{routes: append([]config.Route(nil), routes...)}
	for i := range r.routes {
		c := &r.routes[i]
		c.PathPrefix = strings.TrimSuffix(c.PathPrefix, "/")
		r.loose = append(r.loose, strings.TrimSuffix(Loose(c.PathPrefix), "/"))
		for j, o := range r.routes[:i] {
			if r.loose[j] == r.loose[i] && o.PathPrefix != c.PathPrefix && (o.Host == c.Host || o.Host == "" || c.Host == "") {
				return nil, fmt.Errorf("routes %q and %q: the path prefixes are too similar", o.Name, c.Name)
			}
		}
	}
	return r, nil
}

// Match returns the route for host and path, or nil. A route with an empty host
// matches any host. Path prefixes match on segment boundaries (see
// prefixMatch). The longest matching path prefix wins; on equal length a route with
// an exact host beats a wildcard host, then the first declared route wins.
//
// Match does not change the path. It returns ErrAmbiguous when the path has a
// dot segment or a control character, or when another reading of the path
// belongs to another route: with encoded slashes kept, or the loose reading.
// So the route that is checked is the route that the backend serves.
func (r *Router) Match(host string, u *url.URL) (*config.Route, error) {
	host = NormalizeHost(host)
	best := r.match(host, u.Path, false)
	if best == nil {
		return nil, nil
	}
	loose := Loose(u.Path)
	if hasDotSegment(loose) || strings.ContainsFunc(loose, unicode.IsControl) ||
		r.match(host, loose, true) != best ||
		(u.RawPath != "" && r.match(host, keepSlashes(u.RawPath), false) != best) {
		return nil, ErrAmbiguous
	}
	return best, nil
}

// match finds the route for one reading of the path.
func (r *Router) match(host, path string, loose bool) *config.Route {
	var best *config.Route
	bestLen := 0
	for i := range r.routes {
		c := &r.routes[i]
		prefix := c.PathPrefix
		if loose {
			prefix = r.loose[i]
		}
		if (c.Host != "" && c.Host != host) || !prefixMatch(path, prefix) {
			continue
		}
		if best == nil || len(prefix) > bestLen || (len(prefix) == bestLen && best.Host == "" && c.Host != "") {
			best, bestLen = c, len(prefix)
		}
	}
	return best
}

// Loose returns the most tolerant reading of a decoded path. It decodes until
// nothing changes, reads a backslash as a slash, removes the parameters (";x")
// of each segment and then the empty segments, and ignores the case.
func Loose(path string) string {
	var b strings.Builder
	for seg := range strings.SplitSeq(strings.ReplaceAll(decodeAll(path), `\`, "/"), "/") {
		seg, _, _ = strings.Cut(seg, ";")
		if seg != "" {
			// Upper case first: only so the long s becomes an s.
			b.WriteString("/" + strings.ToLower(strings.ToUpper(seg)))
		}
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// decodeAll decodes %XX until no valid escape is left. It looks at the end of
// the output after each byte, so the work grows only with the length of s.
func decodeAll(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	b := make([]byte, 0, len(s))
	for i := range len(s) {
		b = append(b, s[i])
		for n := len(b) - 3; n >= 0 && b[n] == '%'; n = len(b) - 3 {
			v, err := strconv.ParseUint(string(b[n+1:]), 16, 8)
			if err != nil {
				break
			}
			b = append(b[:n], byte(v))
		}
	}
	return string(b)
}

// keepSlashes decodes a valid encoded path but keeps %2F as text.
func keepSlashes(raw string) string {
	p, _ := url.PathUnescape(strings.NewReplacer("%2F", "%252F", "%2f", "%252F").Replace(raw))
	return p
}

func hasDotSegment(path string) bool {
	return strings.Contains(path+"/", "/./") || strings.Contains(path+"/", "/../")
}

// prefixMatch reports whether prefix matches path on a segment boundary.
// The prefix "/api" matches "/api", "/api/" and "/api/x" but not "/apix". The
// prefix has no slash at the end, so the root is "".
func prefixMatch(path, prefix string) bool {
	rest, ok := strings.CutPrefix(path, prefix)
	return ok && path != "" && (rest == "" || rest[0] == '/')
}

// NormalizeHost returns the host in lower case, without a port and without the
// dot of a fully qualified name.
func NormalizeHost(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
