// Package upstream sends a request to a pool. It is the only place that sees a
// failed attempt before the client gets a byte, so it is the place that can
// try another backend.
package upstream

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"time"

	"github.com/tonywonguf/ferry/internal/balance"
)

// maxAttempts is the largest number of backends that see one request.
const maxAttempts = 3

var (
	// ErrNoBackend means that the pool is empty.
	ErrNoBackend = errors.New("no backend")
	// ErrClient means that the client broke off its own request.
	ErrClient = errors.New("the client did not finish the request")
)

// Call is one request of a client. It holds the backend that the request uses,
// so that the backend counts as busy until the handler ends.
type Call struct {
	pool    *balance.Pool
	backend *balance.Backend
}

type callKey struct{}

// WithCall returns a request that carries a new Call. The handler must call End.
func WithCall(r *http.Request) (*http.Request, *Call) {
	c := &Call{}
	return r.WithContext(context.WithValue(r.Context(), callKey{}, c)), c
}

func (c *Call) use(p *balance.Pool, b *balance.Backend) {
	c.End()
	c.pool, c.backend = p, b
}

// End gives the backend free.
func (c *Call) End() {
	if c.backend != nil {
		c.pool.Release(c.backend)
		c.backend = nil
	}
}

// Transport is the http.RoundTripper of a pool.
type Transport struct {
	Pool *balance.Pool
	Base http.RoundTripper
}

// RoundTrip sends the request to a backend of the pool. When an attempt fails
// and it is safe, it tries another backend.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	call := req.Context().Value(callKey{}).(*Call)
	var body *clientBody
	if req.Body != nil && req.Body != http.NoBody {
		body = &clientBody{ReadCloser: req.Body}
	}
	b := t.Pool.Pick()
	if b == nil {
		return nil, ErrNoBackend
	}
	var tried []*balance.Backend
	for {
		call.use(t.Pool, b)
		clock := startClock(t.Pool.UsesLatency(), body)
		resp, err := t.Base.RoundTrip(attempt(req, b, body))
		if err == nil {
			t.Pool.Answered(b, clock.took(body), resp.StatusCode >= 500)
			return resp, nil
		}
		// The first three are not the fault of the backend.
		if req.Context().Err() != nil {
			return nil, err
		}
		if body != nil && body.broken.Load() {
			return nil, ErrClient
		}
		if !connectionFailed(err) {
			return nil, err
		}
		t.Pool.Failed(b, clock.took(body), err)
		tried = append(tried, b)
		if len(tried) == maxAttempts || !repeatable(req, body, err) {
			return nil, err
		}
		if b = t.Pool.Retry(tried); b == nil {
			return nil, err
		}
	}
}

// clock measures how long a backend works on a request. A backend cannot answer
// before the client has sent the whole body, so the time starts at the end of
// the body. The zero clock is off.
type clock struct{ start time.Time }

func startClock(on bool, body *clientBody) clock {
	if !on {
		return clock{}
	}
	if body != nil {
		body.timed.Store(true)
	}
	return clock{time.Now()}
}

// took returns the time until now, or -1 when it is not known.
func (c clock) took(body *clientBody) time.Duration {
	switch {
	case c.start.IsZero():
		return -1
	case body == nil:
		return time.Since(c.start)
	}
	end := body.end.Load()
	if end == nil {
		return -1 // the answer came before the end of the body
	}
	return time.Since(*end)
}

// attempt returns a copy of req for one backend.
func attempt(req *http.Request, b *balance.Backend, body *clientBody) *http.Request {
	out := *req
	u := *req.URL
	out.URL = &u
	(&httputil.ProxyRequest{Out: &out}).SetURL(b.URL)
	out.Host = req.Host
	if body != nil {
		body.closed.Store(false)
		out.Body = body
	}
	return &out
}

// repeatable reports whether another backend may get the request after err.
// Either the failed backend got nothing, or it does no harm when two backends
// do the work. A timeout is not repeated: the backend may still be busy with the
// request, and more work does not help a slow pool.
func repeatable(req *http.Request, body *clientBody, err error) bool {
	safe := false
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		safe = true
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		// With one of these headers net/http itself sends a request again on a
		// new connection. So the failed dial can be its second attempt.
		h := req.Header
		sent := !safe && (h["Idempotency-Key"] != nil || h["X-Idempotency-Key"] != nil)
		return !sent && (body == nil || !body.read.Load())
	}
	return safe && body == nil && !IsTimeout(err) && req.Header.Get("Upgrade") == ""
}

// connectionFailed reports whether err comes from the connection to the
// backend. Every other error has its reason in the request, for example a
// header that HTTP does not allow, or a call that an HTTP/2 backend refused. If
// such errors counted, one client could mark every backend down.
func connectionFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || IsTimeout(err)
}

// IsTimeout reports whether err is a timeout.
func IsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// clientBody is the request body on its way to a backend. http.Transport closes
// the body when an attempt fails. The next attempt still needs a body that
// nobody has read, so Close keeps that one open. After the first Read there is no
// next attempt, and Close must end a Read that waits for the client: HTTP/2
// returns no error before the Read ends.
type clientBody struct {
	io.ReadCloser
	read   atomic.Bool // a backend may have got a part of the body
	broken atomic.Bool // the client sent a bad body or went away
	closed atomic.Bool // the attempt is over
	timed  atomic.Bool // note the end of the body
	end    atomic.Pointer[time.Time]
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		if b.timed.Load() {
			now := time.Now()
			b.end.CompareAndSwap(nil, &now)
		}
	} else if err != nil && !b.closed.Load() {
		b.broken.Store(true)
	}
	return n, err
}

func (b *clientBody) Close() error {
	b.closed.Store(true)
	if b.read.Load() {
		return b.ReadCloser.Close()
	}
	return nil
}
