// Package metrics keeps request counters and a latency histogram and renders
// them in the Prometheus text exposition format.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Buckets are the upper bounds of the latency histogram, in seconds.
var Buckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type reqKey struct {
	route string
	code  int
}

type hist struct {
	counts []uint64 // per bucket, not cumulative
	inf    uint64
	sum    float64
	count  uint64
}

// Registry is safe for concurrent use.
type Registry struct {
	mu    sync.Mutex
	reqs  map[reqKey]uint64
	hists map[string]*hist
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{reqs: map[reqKey]uint64{}, hists: map[string]*hist{}}
}

// Observe records one finished request.
func (r *Registry) Observe(route string, status int, d time.Duration) {
	sec := d.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs[reqKey{route, status}]++
	h := r.hists[route]
	if h == nil {
		h = &hist{counts: make([]uint64, len(Buckets))}
		r.hists[route] = h
	}
	h.sum += sec
	h.count++
	i := sort.SearchFloat64s(Buckets, sec) // first bound >= sec
	if i == len(Buckets) {
		h.inf++
	} else {
		h.counts[i]++
	}
}

// WriteTo renders all metrics, sorted for stable output.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	keys := make([]reqKey, 0, len(r.reqs))
	for k := range r.reqs {
		keys = append(keys, k)
	}
	reqs := make(map[reqKey]uint64, len(r.reqs))
	for k, v := range r.reqs {
		reqs[k] = v
	}
	routes := make([]string, 0, len(r.hists))
	hs := make(map[string]hist, len(r.hists))
	for k, h := range r.hists {
		routes = append(routes, k)
		c := *h
		c.counts = append([]uint64(nil), h.counts...)
		hs[k] = c
	}
	r.mu.Unlock()

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].code < keys[j].code
	})
	sort.Strings(routes)

	var b strings.Builder
	b.WriteString("# HELP ferry_requests_total Requests handled, by route and status code.\n")
	b.WriteString("# TYPE ferry_requests_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "ferry_requests_total{route=\"%s\",code=\"%d\"} %d\n", escape(k.route), k.code, reqs[k])
	}
	b.WriteString("# HELP ferry_request_duration_seconds Request latency in seconds.\n")
	b.WriteString("# TYPE ferry_request_duration_seconds histogram\n")
	for _, rt := range routes {
		h := hs[rt]
		l := escape(rt)
		var cum uint64
		for i, ub := range Buckets {
			cum += h.counts[i]
			fmt.Fprintf(&b, "ferry_request_duration_seconds_bucket{route=\"%s\",le=\"%s\"} %d\n", l, strconv.FormatFloat(ub, 'g', -1, 64), cum)
		}
		fmt.Fprintf(&b, "ferry_request_duration_seconds_bucket{route=\"%s\",le=\"+Inf\"} %d\n", l, h.count)
		fmt.Fprintf(&b, "ferry_request_duration_seconds_sum{route=\"%s\"} %s\n", l, strconv.FormatFloat(h.sum, 'g', -1, 64))
		fmt.Fprintf(&b, "ferry_request_duration_seconds_count{route=\"%s\"} %d\n", l, h.count)
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

// ServeHTTP serves the metrics page.
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	r.WriteTo(w)
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}
