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
// It prints "listening on ADDR" on stdout when it accepts connections.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	name := flag.String("name", "backend", "body of plain responses")
	h2c := flag.Bool("h2c", false, "also serve HTTP/2 with prior knowledge (h2c)")
	flag.Parse()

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
		Handler:           Handler(*name),
		Protocols:         &p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Fprintf(os.Stdout, "listening on %s\n", ln.Addr())
	log.Fatal(srv.Serve(ln))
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
