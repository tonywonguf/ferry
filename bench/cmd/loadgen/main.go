// Command loadgen runs one benchmark run and prints the result as JSON.
//
//	loadgen -url http://127.0.0.1:8080/ -c 32 -d 10s -warmup 2s [-proto h2c] [-grpc]
//	        [-rate 5000] [-H "Name: value"] [-jwt-secret s] [-scenario name -run 1]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tonywonguf/ferry/bench/loadgen"
	"github.com/tonywonguf/ferry/internal/auth"
)

type headers []string

func (h *headers) String() string     { return strings.Join(*h, ", ") }
func (h *headers) Set(v string) error { *h = append(*h, v); return nil }

// Output is one line of the results file.
type Output struct {
	Scenario string `json:"scenario"`
	Run      int    `json:"run"`
	*loadgen.Result
}

func main() {
	var c loadgen.Config
	var hs headers
	flag.StringVar(&c.URL, "url", "", "target URL")
	flag.IntVar(&c.Concurrency, "c", 32, "workers (concurrent requests)")
	flag.DurationVar(&c.Duration, "d", 10*time.Second, "measured duration")
	flag.DurationVar(&c.Warmup, "warmup", 2*time.Second, "warmup before measuring")
	flag.StringVar(&c.Proto, "proto", "http1", "http1 or h2c")
	flag.BoolVar(&c.GRPC, "grpc", false, "send gRPC-shaped requests (POST application/grpc, needs trailer grpc-status 0)")
	flag.Float64Var(&c.Rate, "rate", 0, "open-loop total requests per second (0 = closed loop)")
	flag.Var(&hs, "H", "request header \"Name: value\" (repeatable)")
	jwtSecret := flag.String("jwt-secret", "", "add a bearer HS256 token signed with this secret (sub bench, exp in 1 hour)")
	scenario := flag.String("scenario", "", "scenario label for the output")
	run := flag.Int("run", 0, "run number for the output")
	flag.Parse()
	if c.URL == "" {
		log.Fatal("-url is required")
	}
	c.Header = http.Header{}
	for _, h := range hs {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			log.Fatalf("bad header %q", h)
		}
		c.Header.Add(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	if *jwtSecret != "" {
		tok := auth.SignHS256(map[string]any{"sub": "bench", "exp": time.Now().Add(time.Hour).Unix()}, []byte(*jwtSecret))
		c.Header.Set("Authorization", "Bearer "+tok)
	}
	r, err := loadgen.Run(context.Background(), c)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(Output{Scenario: *scenario, Run: *run, Result: r}); err != nil {
		log.Fatal(err)
	}
	if r.Errors > 0 {
		fmt.Fprintf(os.Stderr, "loadgen: %d errors, samples %q\n", r.Errors, r.ErrorSamples)
	}
}
