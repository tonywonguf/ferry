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

// slowUpload is the time after which a client that still sends its body holds
// no slot of the backend.
const slowUpload = 100 * time.Millisecond

// ErrClient means that the client broke off its own request.
var ErrClient = errors.New("the client did not finish the request")

// Call is one request of a client. It holds the backend that the request uses,
// so that the request counts as open until the handler ends.
type Call struct{ lease *balance.Lease }

type callKey struct{}

// WithCall returns a request that carries a new Call. The handler must call End.
func WithCall(r *http.Request) (*http.Request, *Call) {
	c := &Call{}
	return r.WithContext(context.WithValue(r.Context(), callKey{}, c)), c
}

func (c *Call) use(l *balance.Lease) {
	c.End()
	c.lease = l
}

// End gives the backend free.
func (c *Call) End() {
	if c.lease != nil {
		c.lease.Release()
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
	lease, err := t.Pool.Pick(req.Context())
	if err != nil {
		return nil, err
	}
	var tried []*balance.Backend
	for {
		call.use(lease)
		var start time.Time
		if lease.Timed {
			start = time.Now()
		}
		if body != nil {
			defer body.watch(lease)()
		}
		resp, err := t.Base.RoundTrip(attempt(req, lease.Backend, body))
		if err == nil {
			lease.Answered(took(start, body), resp.StatusCode >= 500)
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
		lease.Failed(took(start, body), err)
		tried = append(tried, lease.Backend)
		if len(tried) == maxAttempts || !repeatable(req, body, err) {
			return nil, err
		}
		if lease, _ = t.Pool.Retry(req.Context(), tried); lease == nil {
			return nil, err
		}
	}
}

// took returns how long the backend worked on the request, or -1 when that is
// not known. A backend cannot answer before it has the whole body, so the time
// starts at the end of the body. A zero start means that nobody asks.
func took(start time.Time, body *clientBody) time.Duration {
	if start.IsZero() {
		return -1
	}
	if body != nil {
		end := body.end.Load()
		if end == nil {
			return -1 // the answer came before the end of the body
		}
		start = *end
	}
	return time.Since(start)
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
	lease  atomic.Pointer[balance.Lease]
	end    atomic.Pointer[time.Time] // the end of the body, for a timed lease
}

// watch connects the body to the attempt that sends it. The caller must call
// the result when the attempt is over.
func (b *clientBody) watch(l *balance.Lease) (stop func()) {
	b.lease.Store(l)
	if !l.Limited {
		return func() {}
	}
	t := time.AfterFunc(slowUpload, l.SlowUpload)
	return func() { t.Stop() }
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		// The transport can read the end more than one time.
		if l := b.lease.Swap(nil); l != nil {
			if l.Timed {
				now := time.Now()
				b.end.Store(&now)
			}
			if l.Limited {
				l.Uploaded()
			}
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
