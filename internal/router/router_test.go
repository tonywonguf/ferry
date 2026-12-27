package router

import (
	"net/url"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/tonywonguf/ferry/internal/config"
)

func mustNew(t testing.TB, routes []config.Route) *Router {
	t.Helper()
	r, err := New(routes)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func match(t *testing.T, r *Router, host, path string) *config.Route {
	t.Helper()
	got, err := r.Match(host, &url.URL{Path: path})
	if err != nil {
		t.Errorf("Match(%q,%q): %v", host, path, err)
	}
	return got
}

func TestMatch(t *testing.T) {
	r := mustNew(t, []config.Route{
		{Name: "root", PathPrefix: "/"},
		{Name: "api", PathPrefix: "/api/"},
		{Name: "api-v2", PathPrefix: "/api/v2/"},
		{Name: "a-host", Host: "a.example.com", PathPrefix: "/api/"},
		{Name: "tie-first", Host: "t.example.com", PathPrefix: "/x"},
		{Name: "tie-second", Host: "t.example.com", PathPrefix: "/x"},
		{Name: "tie-any", PathPrefix: "/x"},
		{Name: "only-b", Host: "b.example.com", PathPrefix: "/b"},
	})
	tests := []struct {
		host, path, want string
	}{
		{"other.com", "/", "root"},
		{"other.com", "/nothing", "root"},
		{"other.com", "/api/users", "api"},
		{"other.com", "/api/v2/users", "api-v2"},
		{"other.com", "/api", "api"},
		{"a.example.com", "/api/users", "a-host"},
		{"A.Example.COM:8080", "/api/users", "a-host"},
		{"a.example.com.", "/api/users", "a-host"},
		{"a.example.com", "/api/v2/users", "api-v2"},
		{"t.example.com", "/x/1", "tie-first"},
		{"z.example.com", "/x/1", "tie-any"},
		{"b.example.com", "/b", "only-b"},
		{"c.example.com", "/b", "root"},
	}
	for _, tc := range tests {
		got := match(t, r, tc.host, tc.path)
		if got == nil || got.Name != tc.want {
			t.Errorf("Match(%q,%q) = %v, want %s", tc.host, tc.path, got, tc.want)
		}
	}
}

func TestMatchNone(t *testing.T) {
	r := mustNew(t, []config.Route{{Name: "a", Host: "a.com", PathPrefix: "/"}})
	if got := match(t, r, "b.com", "/"); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	if got := match(t, mustNew(t, nil), "a.com", "/"); got != nil {
		t.Fatalf("empty router returned %v", got)
	}
}

func TestPrefixSegmentBoundary(t *testing.T) {
	tests := []struct {
		path, prefix string
		want         bool
	}{
		{"/api", "/api", true},
		{"/api/", "/api", true},
		{"/api/x", "/api", true},
		{"/apix", "/api", false},
		{"/ap", "/api", false},
		{"/api-v2/x", "/api", false},
		{"/api/x", "/api/", true},
		{"/api/", "/api/", true},
		{"/api", "/api/", true},
		{"/apix", "/api/", false},
		{"", "/", false},
		{"*", "/", false},
		{"/", "/", true},
		{"/anything", "/", true},
		{"/a/b/c", "/a/b", true},
		{"/a/bc", "/a/b", false},
	}
	for _, tc := range tests {
		if got := prefixMatch(tc.path, strings.TrimSuffix(tc.prefix, "/")); got != tc.want {
			t.Errorf("prefixMatch(%q, %q) = %v, want %v", tc.path, tc.prefix, got, tc.want)
		}
	}
}

func TestMatchSegmentBoundary(t *testing.T) {
	r := mustNew(t, []config.Route{
		{Name: "api", PathPrefix: "/api"},
		{Name: "apix", PathPrefix: "/apix"},
		{Name: "api-slash", PathPrefix: "/api/v1/"},
	})
	tests := []struct{ path, want string }{
		{"/api", "api"},
		{"/api/users", "api"},
		{"/apix", "apix"},
		{"/apix/y", "apix"},
		{"/api/v1/x", "api-slash"},
		{"/api/v1", "api-slash"},
	}
	for _, tc := range tests {
		got := match(t, r, "h", tc.path)
		if got == nil || got.Name != tc.want {
			t.Errorf("Match(%q) = %v, want %s", tc.path, got, tc.want)
		}
	}
	if got := match(t, r, "h", "/apiz"); got != nil {
		t.Errorf("Match(/apiz) = %s, want nil (no segment boundary)", got.Name)
	}
}

// request parses a request target as net/http does.
func request(t testing.TB, target string) *url.URL {
	t.Helper()
	u, err := url.ParseRequestURI(target)
	if err != nil {
		t.Skip(err)
	}
	return u
}

func TestAmbiguous(t *testing.T) {
	r := mustNew(t, []config.Route{
		{Name: "root", PathPrefix: "/"},
		{Name: "Upper", PathPrefix: "/Upper"},
		{Name: "pub", PathPrefix: "/pub/"},
		{Name: "accent", PathPrefix: "/café"},
		{Name: "only", Host: "only", PathPrefix: "/x"},
	})
	tests := []struct{ host, target, want string }{ // want "" means refused
		{"h", "/Upper/a", "Upper"},
		{"h", "/upper/a", ""},
		{"h", "/pub/a%2Fb", "pub"},
		{"h", "/pub%2Fa", ""}, // one segment for a backend that keeps %2F
		{"h", "/pub%2fa", ""},
		{"h", "/a%2Fpub", "root"},
		{"h", "/caf%C3%A9/x", "accent"},
		{"h", "/caf%c3%a9", "accent"},
		{"h", "/CAF%C3%89", ""},
		{"h", "/a/./b", ""},
		{"h", "/a/.", ""},
		{"h", "/a/..", ""},
		{"h", "/a/...", "root"},
		{"h", "/a.", "root"},
		{"h", "/.a", "root"},
		{"h", "/a%7f", ""},
		{"h", "/a%c2%85", ""},
		{"h", "/%%32%65%%32%65/a", ""},
	}
	for _, tc := range tests {
		u, err := url.ParseRequestURI(tc.target)
		if err != nil { // net/http refuses it before ferry does
			if tc.want != "" {
				t.Errorf("%s: %v", tc.target, err)
			}
			continue
		}
		got, err := r.Match(tc.host, u)
		if tc.want == "" {
			if err != ErrAmbiguous || got != nil {
				t.Errorf("Match(%s) = %v, %v, want ErrAmbiguous", tc.target, got, err)
			}
		} else if err != nil || got == nil || got.Name != tc.want {
			t.Errorf("Match(%s) = %v, %v, want %s", tc.target, got, err, tc.want)
		}
	}
	// No route in the plain reading means that no backend is asked.
	if got, err := mustNew(t, []config.Route{{Name: "x", PathPrefix: "/x"}}).Match("h", request(t, "//x")); got != nil || err != nil {
		t.Errorf("got %v, %v, want no route", got, err)
	}
}

func TestLoose(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "/",
		"/":                "/",
		"//":               "/",
		"/;":               "/",
		"/A//b/":           "/a/b",
		`/a\B`:             "/a/b",
		"/a;x/b;y;z":       "/a/b",
		"/%41":             "/a",
		"/%2525252e/":      "/.",
		"/%%32e":           "/.",
		"/%2%35%32e":       "/.",
		"%41":              "/a",
		"/100%":            "/100%",
		"/%zz/%2":          "/%zz/%2",
		"/a%3Bb/c%2Fd%5Ce": "/a/c/d/e",
		"/\u212a":          "/k",      // the Kelvin sign
		"/\u017fecret":     "/secret", // the long s
	} {
		if got := Loose(in); got != want {
			t.Errorf("Loose(%q) = %q, want %q", in, got, want)
		}
	}
	// A long chain of escapes must cost linear time.
	if got := Loose("/%" + strings.Repeat("25", 500_000)); got != "/%" {
		t.Errorf("long chain: got %d bytes", len(got))
	}
}

// FuzzMatch compares the router with backends that read a path in other ways.
// When Match accepts a request, each of them must see the same route.
func FuzzMatch(f *testing.F) {
	for _, s := range []string{"/public/../admin", "//admin", "/x/..%2fadmin", "/x/..;/admin", "/%5cadmin", "/ADMIN", "/admin%2f..", "/%252e%252e/admin", "/files/a%2Fb", "/admin;x", "/;/admin"} {
		f.Add(s)
	}
	r := mustNew(f, []config.Route{{Name: "root", PathPrefix: "/"}, {Name: "admin", PathPrefix: "/admin"}, {Name: "deep", PathPrefix: "/admin/open/"}})
	decode := func(p string) string {
		if d, err := url.PathUnescape(p); err == nil {
			return d
		}
		return p
	}
	params := regexp.MustCompile(`;[^/]*`)
	backends := map[string]func(raw string) string{
		"clean the raw path":       path.Clean,
		"decode, clean":            func(p string) string { return path.Clean(decode(p)) },
		"clean, decode":            func(p string) string { return decode(path.Clean(p)) },
		"clean, decode, clean":     func(p string) string { return path.Clean(decode(path.Clean(p))) },
		"decode two times, clean":  func(p string) string { return path.Clean(decode(decode(p))) },
		"backslash is a slash":     func(p string) string { return path.Clean(strings.ReplaceAll(decode(p), `\`, "/")) },
		"no parameters, clean":     func(p string) string { return path.Clean(decode(params.ReplaceAllString(p, ""))) },
		"decode, no parameters":    func(p string) string { return path.Clean(params.ReplaceAllString(decode(p), "")) },
		"ignore the case":          func(p string) string { return strings.ToLower(path.Clean(decode(p))) },
		"stop at a zero character": func(p string) string { p, _, _ = strings.Cut(decode(p), "\x00"); return path.Clean(p) },
	}
	route := func(p string) string {
		switch {
		case p == "/admin/open" || strings.HasPrefix(p, "/admin/open/"):
			return "deep"
		case p == "/admin" || strings.HasPrefix(p, "/admin/"):
			return "admin"
		}
		return "root"
	}
	f.Fuzz(func(t *testing.T, target string) {
		u := request(t, target)
		if u.Path == "" || u.Host != "" {
			t.Skip()
		}
		got, err := r.Match("h", u)
		if err != nil || got == nil {
			return
		}
		raw := u.EscapedPath() // what ferry sends
		for name, read := range backends {
			if want := route(read(raw)); want != got.Name {
				t.Errorf("%q: ferry checks %s, a backend that does %q serves %s", raw, got.Name, name, want)
			}
		}
	})
}

func TestSimilarPrefixes(t *testing.T) {
	route := func(name, host, prefix string) config.Route {
		return config.Route{Name: name, Host: host, PathPrefix: prefix}
	}
	for _, tc := range []struct {
		a, b config.Route
		ok   bool
	}{
		{route("a", "", "/x"), route("b", "", "/X"), false},
		{route("a", "h", "/x"), route("b", "", "/X/"), false},
		{route("a", "", "/x"), route("b", "h", "/x//"), false},
		{route("a", "g", "/x"), route("b", "h", "/X"), true},
		{route("a", "", "/x"), route("b", "", "/x"), true},
		{route("a", "", "/x"), route("b", "h", "/x/"), true},
		{route("a", "", "/x"), route("b", "", "/xy"), true},
	} {
		if _, err := New([]config.Route{tc.a, tc.b}); (err == nil) != tc.ok {
			t.Errorf("prefixes %q and %q: error %v, want ok %v", tc.a.PathPrefix, tc.b.PathPrefix, err, tc.ok)
		}
	}
	// "/x" and "/x/" are the same prefix. The exact host still wins.
	r := mustNew(t, []config.Route{route("any", "", "/x/"), route("host", "h", "/x")})
	if got := match(t, r, "h", "/x/1"); got == nil || got.Name != "host" {
		t.Errorf("got %v, want the route with the host", got)
	}
}
