// Command openload runs one load test and prints the result as a JSON line.
//
//	openload -addr 127.0.0.1:8080 -rate 20000 -conns 64 -d 10s
//	openload -addr 127.0.0.1:8443 -proto h2 -conns 32 -rate 5000
//	openload -addr 127.0.0.1:8080 -rate 0        # closed loop: the ceiling
package main

import (
	"encoding/json"
	"flag"
	"log"
	"os"
	"strings"
	"time"

	"github.com/tonywonguf/ferry/bench/openloop"
)

type headers [][2]string

func (h *headers) String() string { return "" }
func (h *headers) Set(v string) error {
	k, val, _ := strings.Cut(v, ":")
	*h = append(*h, [2]string{strings.TrimSpace(k), strings.TrimSpace(val)})
	return nil
}

func main() {
	var c openloop.Config
	flag.StringVar(&c.Addr, "addr", "", "host:port")
	flag.StringVar(&c.Path, "path", "/", "request path")
	flag.StringVar(&c.Proto, "proto", "h1", "h1, h2 (TLS) or h2c")
	flag.BoolVar(&c.GRPC, "grpc", false, "gRPC-shaped requests (h2 or h2c)")
	flag.IntVar(&c.Conns, "conns", 64, "connections")
	flag.IntVar(&c.Threads, "threads", 3, "generator threads (h1)")
	flag.Float64Var(&c.Rate, "rate", 0, "requests per second, Poisson arrivals (0 = closed loop)")
	flag.DurationVar(&c.Duration, "d", 5*time.Second, "measured time")
	flag.DurationVar(&c.Warmup, "warmup", time.Second, "time before measuring")
	flag.DurationVar(&c.Grace, "grace", 2*time.Second, "wait for late answers")
	flag.DurationVar(&c.SLO, "slo", 100*time.Millisecond, "an answer within this time is good")
	flag.Uint64Var(&c.Seed, "seed", 1, "seed of the arrival times")
	flag.Var((*headers)(&c.Header), "H", "request header \"Name: value\" (repeatable)")
	target := flag.String("target", "", "label for the output")
	run := flag.Int("run", 0, "run number for the output")
	flag.Parse()
	f := openloop.RunH2
	if c.Proto == "h1" {
		f = openloop.RunH1
	}
	r, err := f(c)
	if err != nil {
		log.Fatalf("%s: %v", *target, err)
	}
	json.NewEncoder(os.Stdout).Encode(struct {
		Target string `json:"target"`
		Run    int    `json:"run"`
		*openloop.Result
	}{*target, *run, r})
}
