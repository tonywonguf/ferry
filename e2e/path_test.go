package e2e

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rawStatus sends one HTTP/1.1 request exactly as written, so no client library
// cleans the path or the host first.
func rawStatus(t *testing.T, addr, target, host string, hdr ...string) int {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	h := ""
	for _, l := range hdr {
		h += l + "\r\n"
	}
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\n%sConnection: close\r\n\r\n", target, host, h)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// pathHeaders returns the headers that a backend could take for the path or for
// the address of the client. A CGI or WSGI backend reads "_" as "-".
func pathHeaders(h http.Header) string {
	out := ""
	for name, v := range h {
		switch strings.ToUpper(strings.ReplaceAll(name, "-", "_")) {
		case "X_ORIGINAL_URL", "X_REWRITE_URL":
			out += name
		case "X_FORWARDED_FOR":
			if len(v) != 1 || v[0] != "127.0.0.1" {
				out += name
			}
		}
	}
	return out
}

// TestOnePath makes sure that the router and the backend read the same path. A
// request must not get around the JWT or the rate limit of a route with a path
// that the router reads in one way and the backend in another.
func TestOnePath(t *testing.T) {
	seen := make(chan string, 1000)
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Host + " " + r.RequestURI + " " + pathHeaders(r.Header)
	}))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{strings.TrimPrefix(be.URL, "http://")}, `[
		{"name":"open","path_prefix":"/","pool":"p"},
		{"name":"admin","path_prefix":"/admin","pool":"p","auth":{"type":"jwt","secret_env":"S"}},
		{"name":"staff","path_prefix":"/staff/","pool":"p","auth":{"type":"jwt","secret_env":"S"}},
		{"name":"limited","path_prefix":"/limited","pool":"p","rate_limit":{"rate":0.001,"burst":1}},
		{"name":"vhost","host":"Secret.example.com.","path_prefix":"/","pool":"p","auth":{"type":"jwt","secret_env":"S"}}]`), "S=x")

	refused := []string{
		"/admin", "/admin/x", "/%61dmin", // the plain way in
		"/public/../admin", "/public/%2e%2e/admin", "/public/.%2E/admin", "/./admin", // dot segments
		"/admin/..", "/admin/../public", "/..", "/x/.",
		"//admin", "///admin/x", "/x//../admin", // empty segments
		"/x/..%2fadmin", "/x/..%2Fadmin", "/.%2fadmin", "/%2fadmin", "/%2Fadmin", "/admin%2fx", "/admin%2F..", // encoded slashes
		"/%5cadmin", `/\admin`, `/x\..\admin`, "/x%5c..%5cadmin", `/admin\x`, // backslashes
		"/admin;x", "/admin;x=1/y", "/x/..;/admin", "/;/admin", "/;a=b/admin", "/%3b/admin", "/admin%3bx", // parameters
		"/ADMIN", "/Admin/x", "/aDmin", "/%C5%BFtaff", "/adm%C4%B1n", // case, with the long s and the i without a dot
		"/staff", "/staff/", "/staff/x", "/Staff", "//staff", "/x/../staff", // trailing slash
		"/%252e%252e/admin", "/x/%252e%252e/admin", "/%2561dmin", "/%252fadmin", "/x/%25252e%25252e/admin", // decoded two times
		"/admin%00", "/admin%00.css", "/admin%0a", "/admin%09", // control characters
	}
	for _, p := range refused {
		if code := rawStatus(t, f.addr, p, "a"); code != 400 && code != 401 {
			t.Errorf("GET %s without a token: status %d, want 400 or 401", p, code)
		}
	}
	for _, h := range []string{"secret.example.com", "SECRET.example.com", "secret.example.com.", "secret.example.com:80", "secret.example.com.:80"} {
		if code := rawStatus(t, f.addr, "/", h); code != 401 {
			t.Errorf("Host %s without a token: status %d, want 401", h, code)
		}
	}
	if code := rawStatus(t, f.addr, "http://secret.example.com/", "a"); code != 401 {
		t.Errorf("absolute target without a token: status %d, want 401", code)
	}
	for len(seen) > 0 {
		t.Errorf("the backend got %q", <-seen)
	}

	// The bucket of /limited holds one request.
	if code := rawStatus(t, f.addr, "/limited", "a"); code != 200 {
		t.Fatalf("first request to /limited: status %d", code)
	}
	<-seen
	for _, p := range []string{"/limited", "//limited", "/x/../limited", "/LIMITED", "/limited;x", "/%2flimited"} {
		if code := rawStatus(t, f.addr, p, "a"); code != 400 && code != 429 {
			t.Errorf("GET %s after the limit: status %d, want 400 or 429", p, code)
		}
	}

	// A path with one meaning goes to the backend unchanged.
	for _, p := range []string{"/", "/a//b", "/files/a%2Fb", "/caf%C3%A9", "/a..b/...", "/x;v=1", "/A/B", "/%25", "/100%25/x", "/a%20b", "/.well-known/x", "/administrator", "/staffx", "/x/admin", "/a?p=/../admin"} {
		if code := rawStatus(t, f.addr, p, "a"); code != 200 {
			t.Errorf("GET %s: status %d, want 200", p, code)
			continue
		}
		if got := <-seen; got != "a "+p+" " {
			t.Errorf("GET %s: the backend got %q", p, got)
		}
	}

	// Some frameworks take the path from these headers.
	if code := rawStatus(t, f.addr, "/", "a", "X-Original-URL: /admin", "X-Rewrite-URL: /admin",
		"X_Original_URL: /admin", "x_rewrite-url: /admin", "X_Forwarded_For: 10.0.0.1"); code != 200 {
		t.Errorf("status %d, want 200", code)
	} else if got := <-seen; got != "a / " {
		t.Errorf("the backend got %q, want no path in a header", got)
	}
}
