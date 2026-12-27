package openloop

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// h1conn is one keep-alive connection. One request at a time uses it.
type h1conn struct {
	fd   int
	due  time.Duration
	busy bool
	buf  []byte // the answer read so far
	n    int
}

// RunH1 sends GET requests (POST with a Body) over HTTP/1.1. Each thread owns its connections
// and busy-polls them, so a request is written and its answer read without a
// goroutine switch. Answers need a Content-Length.
func RunH1(c Config) (*Result, error) {
	ta, err := net.ResolveTCPAddr("tcp4", c.Addr)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	method := "GET"
	if c.Body != "" {
		method = "POST"
	}
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, c.Path, c.Addr)
	if c.Body != "" {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(c.Body))
	}
	for _, h := range c.Header {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n" + c.Body)

	threads := max(1, min(c.Threads, c.Conns))
	ts := make([]*tally, threads)
	errs := make([]error, threads)
	start := time.Now().Add(50 * time.Millisecond)
	var wg sync.WaitGroup
	for i := range threads {
		ts[i] = &tally{codes: map[int]int64{}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			sa := &syscall.SockaddrInet4{Port: ta.Port, Addr: [4]byte(ta.IP.To4())}
			w := &h1worker{c: c, sa: sa, req: []byte(b.String()), t: ts[i], start: start}
			conns := c.Conns / threads
			if i < c.Conns%threads {
				conns++
			}
			if c.Rate > 0 {
				w.gap = gaps(c.Rate/float64(threads), c.Seed, uint64(i))
			}
			errs[i] = w.run(conns)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return summarize(c, ts), nil
}

type h1worker struct {
	c     Config
	sa    syscall.Sockaddr
	req   []byte
	t     *tally
	start time.Time
	gap   func() time.Duration // nil in closed loop
	epfd  int
	conns []*h1conn
	free  []*h1conn
}

func (w *h1worker) dial() (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	if err := syscall.Connect(fd, w.sa); err != nil {
		syscall.Close(fd)
		return 0, fmt.Errorf("connect: %w", err)
	}
	syscall.SetsockoptInt(fd, syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1)
	syscall.SetNonblock(fd, true)
	return fd, nil
}

func (w *h1worker) watch(i int) error {
	ev := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(i)}
	return syscall.EpollCtl(w.epfd, syscall.EPOLL_CTL_ADD, w.conns[i].fd, &ev)
}

func (w *h1worker) run(conns int) error {
	var err error
	if w.epfd, err = syscall.EpollCreate1(0); err != nil {
		return err
	}
	defer syscall.Close(w.epfd)
	defer func() {
		for _, c := range w.conns {
			syscall.Close(c.fd)
		}
	}()
	for i := range conns {
		fd, err := w.dial()
		if err != nil {
			return err
		}
		w.conns = append(w.conns, &h1conn{fd: fd, buf: make([]byte, 64<<10)})
		if err := w.watch(i); err != nil {
			return err
		}
	}
	w.free = append(w.free, w.conns...)

	from := w.c.Warmup
	end := from + w.c.Duration
	stop := end + w.c.Grace
	var next time.Duration
	var queue []time.Duration // due times that found no free connection
	head, inflight := 0, 0
	events := make([]syscall.EpollEvent, 256)
loop:
	for {
		now := time.Since(w.start)
		if now < 0 {
			continue
		}
		if now >= stop {
			break
		}
		if w.gap == nil {
			for len(w.free) > 0 && now < end {
				w.send(now, now)
				inflight++
			}
			if now >= end && inflight == 0 {
				break
			}
		} else {
			for next <= now && next < end {
				if next >= from {
					w.t.due++
				}
				queue = append(queue, next)
				next += w.gap()
			}
			for head < len(queue) && len(w.free) > 0 {
				w.send(queue[head], now)
				head++
				inflight++
			}
			if head == len(queue) {
				queue, head = queue[:0], 0
				if next >= end && inflight == 0 {
					break loop
				}
			}
		}
		n, err := syscall.EpollWait(w.epfd, events, 0)
		if err != nil && err != syscall.EINTR {
			return err
		}
		if n <= 0 {
			continue
		}
		now = time.Since(w.start)
		for _, ev := range events[:n] {
			c := w.conns[ev.Fd]
			code, done, err := c.read()
			if err != nil {
				if c.busy {
					inflight--
					w.free = append(w.free, c)
					if c.due >= from {
						w.t.errors++
						if w.gap == nil {
							w.t.due++
						}
					}
				}
				// Replace the connection. A close between two requests (the
				// keep-alive limit of a server) is not an error.
				syscall.Close(c.fd)
				if c.fd, err = w.dial(); err != nil {
					return err
				}
				c.busy, c.n = false, 0
				if err := w.watch(int(ev.Fd)); err != nil {
					return err
				}
				continue
			}
			if !done {
				continue
			}
			inflight--
			c.busy = false
			w.free = append(w.free, c)
			if c.due < from {
				continue
			}
			if w.gap == nil {
				if now > end {
					continue
				}
				w.t.due++
			}
			w.t.done(code, now-c.due, now <= end)
		}
	}
	if w.gap == nil {
		return nil
	}
	for _, c := range w.conns {
		if c.busy && c.due >= from {
			w.t.unfinished++
		}
	}
	for _, d := range queue[head:] {
		if d >= from {
			w.t.unfinished++
		}
	}
	return nil
}

func (w *h1worker) send(due, now time.Duration) {
	c := w.free[len(w.free)-1]
	w.free = w.free[:len(w.free)-1]
	c.due, c.busy, c.n = due, true, 0
	w.t.all++
	// The request is far smaller than the socket buffer, so a write is whole.
	// A dead connection shows as an error when it is read.
	syscall.Write(c.fd, w.req)
	if w.gap != nil && due >= w.c.Warmup {
		w.t.late = append(w.t.late, now-due)
	}
}

var errClosed = errors.New("connection closed")

// read reads what is there. done reports a complete answer.
func (c *h1conn) read() (code int, done bool, err error) {
	n, err := syscall.Read(c.fd, c.buf[c.n:])
	if err == syscall.EAGAIN || err == syscall.EINTR {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if n == 0 || !c.busy {
		return 0, false, errClosed
	}
	c.n += n
	return parseAnswer(c.buf[:c.n])
}

// parseAnswer reports the status code of a complete HTTP/1.1 answer. It only
// knows bodies with a Content-Length.
func parseAnswer(b []byte) (code int, done bool, err error) {
	h := bytes.Index(b, []byte("\r\n\r\n"))
	if h < 0 {
		if len(b) >= 32<<10 {
			return 0, false, errors.New("header too large")
		}
		return 0, false, nil
	}
	if h < 12 || !bytes.HasPrefix(b, []byte("HTTP/1.1 ")) {
		return 0, false, errors.New("bad status line")
	}
	if code, err = strconv.Atoi(string(b[9:12])); err != nil {
		return 0, false, err
	}
	length := -1
	for line := range bytes.SplitSeq(b[:h], []byte("\r\n")) {
		k, v, ok := bytes.Cut(line, []byte(":"))
		if ok && len(k) == 14 && bytes.EqualFold(k, []byte("content-length")) {
			if length, err = strconv.Atoi(string(bytes.TrimSpace(v))); err != nil {
				return 0, false, err
			}
		}
	}
	if length < 0 {
		return 0, false, errors.New("answer without Content-Length")
	}
	return code, len(b) >= h+4+length, nil
}
