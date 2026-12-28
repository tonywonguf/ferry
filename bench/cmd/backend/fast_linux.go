package main

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"runtime"
	"syscall"
)

// serveFast answers every HTTP/1.1 request without a body with the same bytes
// from one thread. It is for throughput runs: with the net/http backend the
// backend, and not the proxy, is the limit of a fast proxy.
func serveFast(addr, body string) {
	runtime.LockOSThread()
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		log.Fatal(err)
	}
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		log.Fatal(err)
	}
	lfd := int(f.Fd())
	syscall.SetNonblock(lfd, true)
	ep, err := syscall.EpollCreate1(0)
	if err != nil {
		log.Fatal(err)
	}
	add := func(fd int) {
		syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)})
	}
	add(lfd)
	answer := fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	open := map[int][]byte{} // unfinished request bytes per connection
	events := make([]syscall.EpollEvent, 256)
	buf := make([]byte, 64<<10)
	fmt.Fprintf(os.Stdout, "listening on %s\n", ln.Addr())
	for {
		n, err := syscall.EpollWait(ep, events, -1)
		if err != nil && err != syscall.EINTR {
			log.Fatal(err)
		}
		for i := range max(n, 0) {
			fd := int(events[i].Fd)
			if fd == lfd {
				if c, _, err := syscall.Accept4(lfd, syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC); err == nil {
					syscall.SetsockoptInt(c, syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1)
					add(c)
				}
				continue
			}
			r, err := syscall.Read(fd, buf)
			if err == syscall.EAGAIN || err == syscall.EINTR {
				continue
			}
			if r <= 0 {
				syscall.Close(fd)
				delete(open, fd)
				continue
			}
			b := buf[:r]
			if old := open[fd]; len(old) > 0 {
				b = append(old, b...)
			}
			for {
				_, rest, ok := bytes.Cut(b, []byte("\r\n\r\n"))
				if !ok {
					break
				}
				syscall.Write(fd, answer)
				b = rest
			}
			if len(b) > 0 {
				open[fd] = bytes.Clone(b)
			} else if len(open[fd]) > 0 {
				delete(open, fd)
			}
		}
	}
}
