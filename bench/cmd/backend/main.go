// Command backend is the test and benchmark upstream for ferry. It serves
// HTTP/1.1 and, with -h2c, HTTP/2 with prior knowledge on one plain listener.
//
//	GET  .../healthz           200 "ok"
//	GET  .../headers           the X-Forwarded-For values, one per line
//	POST with application/grpc echoes the request body as the response body
//	                           and sends the trailers grpc-status 0 and
//	                           grpc-message "ok" (a gRPC-shaped exchange)
//	any other request          200 with the -name value as the body
//
//	GET  .../count             how many plain requests it got so far
//
// With -service and -workers it has a known capacity (see Limit). SIGUSR1
// breaks it in the way that -bad names. Health checks still pass then.
//
// It prints "listening on ADDR" on stdout when it accepts connections.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	name := flag.String("name", "backend", "body of plain responses")
	h2c := flag.Bool("h2c", false, "also serve HTTP/2 with prior knowledge (h2c)")
	service := flag.Duration("service", 0, "time that a plain request takes (0 = none)")
	exp := flag.Bool("exp", false, "the service times are exponential with the mean -service, not constant")
	bad := flag.String("bad", "500", "what SIGUSR1 does: 500 (answer 500 at once), reset (close the connection) or slow (100 ms for each request)")
	workers := flag.Int("workers", 0, "plain requests served at the same time; the others wait in line (0 = no limit)")
	fast := flag.Bool("fast", false, "answer requests without a body from one epoll thread, without net/http (for throughput runs)")
	flag.Parse()
	if *fast {
		serveFast(*addr, *name)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	var p http.Protocols
	p.SetHTTP1(true)
	if *h2c {
		p.SetUnencryptedHTTP2(true)
	}
	srv := &http.Server{
		Handler:           breakable(Limit(Handler(*name), *workers, *service, *exp), *bad),
		Protocols:         &p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Fprintf(os.Stdout, "listening on %s\n", ln.Addr())
	log.Fatal(srv.Serve(ln))
}

// Limit gives h a capacity: workers requests at a time, service long each, so
// workers/service requests per second. More load makes a line that has no end,
// as in a server without overload control. Health checks skip the line.
func Limit(h http.Handler, workers int, service time.Duration, exp bool) http.Handler {
	if service <= 0 {
		return h
	}
	duration := func() time.Duration {
		if exp {
			return time.Duration(rand.ExpFloat64() * float64(service))
		}
		return service
	}
	var slots chan struct{}
	if workers > 0 {
		slots = make(chan struct{}, workers)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/healthz") {
			if slots != nil {
				slots <- struct{}{}
			}
			time.Sleep(duration())
			if slots != nil {
				<-slots
			}
		}
		h.ServeHTTP(w, r)
	})
}

// breakable counts the plain requests, and breaks h after SIGUSR1.
func breakable(h http.Handler, bad string) http.Handler {
	var count atomic.Int64
	var broken atomic.Bool
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR1)
	go func() {
		<-c
		broken.Store(true)
	}()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/count"):
			fmt.Fprint(w, count.Load())
			return
		case strings.HasSuffix(r.URL.Path, "/healthz"):
			h.ServeHTTP(w, r)
			return
		}
		count.Add(1)
		if broken.Load() {
			switch bad {
			case "500":
				http.Error(w, "broken", http.StatusInternalServerError)
				return
			case "reset":
				panic(http.ErrAbortHandler)
			case "slow":
				time.Sleep(100 * time.Millisecond)
			}
		}
		h.ServeHTTP(w, r)
	})
}

// Handler returns the backend handler.
func Handler(name string) http.Handler {
	body := []byte(name)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc"):
			msg, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			w.Write(msg)
			w.Header().Set("Grpc-Status", "0")
			w.Header().Set("Grpc-Message", "ok")
		case strings.HasSuffix(r.URL.Path, "/healthz"):
			io.WriteString(w, "ok")
		case strings.HasSuffix(r.URL.Path, "/headers"):
			io.WriteString(w, strings.Join(r.Header.Values("X-Forwarded-For"), "\n"))
		default:
			w.Header().Set("Content-Type", "text/plain")
			w.Write(body)
		}
	})
}
