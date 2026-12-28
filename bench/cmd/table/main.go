// Command table turns the JSON lines of bench/suite.sh and bench/cmd/faults into
// Markdown tables: the median of the runs with the smallest and largest value
// in brackets.
//
//	table bench/results/20261227/results.jsonl
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/tonywonguf/ferry/bench/openloop"
)

// Line is one run.
type Line struct {
	Mode      string  `json:"mode"`
	Target    string  `json:"target"`
	Busy      float64 `json:"busy"`
	Throttled float64 `json:"throttled_ms"`
	ProxyCPU  float64 `json:"proxy_cpu_ms"`
	Scenario  string  `json:"scenario"` // set by faults
	Capacity  float64 `json:"capacity"`
	Attempts  float64 `json:"attempts"`
	openloop.Result
}

// cost is the CPU time of the proxy for one request, in microseconds.
func (l Line) cost() float64 {
	if l.All == 0 {
		return 0
	}
	return l.ProxyCPU * 1000 / float64(l.All)
}

// spread is the median of xs and its range.
type spread struct{ med, min, max float64 }

func spreadOf(xs []float64) spread {
	slices.Sort(xs)
	n := len(xs)
	if n == 0 {
		return spread{}
	}
	m := xs[n/2]
	if n%2 == 0 {
		m = (xs[n/2-1] + xs[n/2]) / 2
	}
	return spread{m, xs[0], xs[n-1]}
}

func (s spread) String() string { return fmt.Sprintf("%.0f [%.0f, %.0f]", s.med, s.min, s.max) }

func (s spread) percent() string {
	return fmt.Sprintf("%.1f [%.1f, %.1f]", 100*s.med, 100*s.min, 100*s.max)
}

// over returns the spread of f over the runs.
func over(ls []Line, f func(Line) float64) spread {
	xs := make([]float64, len(ls))
	for i, l := range ls {
		xs[i] = f(l)
	}
	return spreadOf(xs)
}

func read(r io.Reader) ([]Line, error) {
	var out []Line
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var l Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return nil, fmt.Errorf("line %d: %w", len(out)+1, err)
		}
		out = append(out, l)
	}
	return out, sc.Err()
}

// valid splits off the runs that something else on the machine disturbed.
func valid(ls []Line, maxBusy, maxThrottled float64) (good []Line, dropped int) {
	for _, l := range ls {
		if l.Busy > maxBusy || l.Throttled > maxThrottled {
			dropped++
			continue
		}
		good = append(good, l)
	}
	return good, dropped
}

type key struct {
	mode   string
	rate   float64
	target string
}

func write(w io.Writer, ls []Line) {
	var order []key
	groups := map[key][]Line{}
	for _, l := range ls {
		k := key{l.Mode, l.Rate, l.Target}
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], l)
	}
	slices.SortStableFunc(order, func(a, b key) int {
		if a.mode != b.mode {
			return 0
		}
		return int(a.rate - b.rate)
	})
	last := key{mode: "none"}
	for _, k := range order {
		if k.mode != last.mode || k.rate != last.rate {
			load := fmt.Sprintf("%.0f requests per second offered", k.rate)
			if k.rate == 0 {
				load = "closed loop (ceiling)"
			}
			fmt.Fprintf(w, "\n**%s, %s**\n\n| proxy | runs | answered per second | p50 µs | p99 µs | p99.9 µs | proxy CPU µs per request | failed |\n|---|---|---|---|---|---|---|---|\n", k.mode, load)
		}
		last = k
		g := groups[k]
		pick := func(f func(Line) float64) spread { return over(g, f) }
		failed := int64(0)
		for _, l := range g {
			failed += l.Due - l.OK
		}
		fmt.Fprintf(w, "| %s | %d | %s | %s | %s | %s | %s | %d |\n", k.target, len(g),
			pick(func(l Line) float64 { return l.RPS }), pick(func(l Line) float64 { return l.P50 }),
			pick(func(l Line) float64 { return l.P99 }), pick(func(l Line) float64 { return l.P999 }),
			pick(Line.cost), failed)
	}
}

// inTime is the number of 2xx answers within the time limit of the generator.
func (l Line) inTime() float64 { return l.Good * l.Seconds }

// writeFaults writes one table for each scenario of bench/cmd/faults.
func writeFaults(w io.Writer, ls []Line) {
	var scenarios, targets []string
	groups := map[[2]string][]Line{}
	for _, l := range ls {
		k := [2]string{l.Scenario, l.Target}
		groups[k] = append(groups[k], l)
		if !slices.Contains(scenarios, l.Scenario) {
			scenarios = append(scenarios, l.Scenario)
		}
		if !slices.Contains(targets, l.Target) {
			targets = append(targets, l.Target)
		}
	}
	due := func(l Line) float64 { return float64(l.Due) }
	for _, s := range scenarios {
		overload := strings.HasPrefix(s, "overload")
		if overload {
			fmt.Fprintf(w, "\n**%s of the capacity**\n\n| proxy | runs | capacity per second | good answers, %% of the capacity | refused, %% of the requests | p50 ms | p99 ms |\n|---|---|---|---|---|---|---|\n", s)
		} else {
			fmt.Fprintf(w, "\n**%s**\n\n| proxy | runs | requests | failed | later than 100 ms | p50 ms | p99 ms | attempts for each request |\n|---|---|---|---|---|---|---|---|\n", s)
		}
		for _, t := range targets {
			g := groups[[2]string{s, t}]
			if len(g) == 0 {
				continue
			}
			p50 := over(g, func(l Line) float64 { return l.P50 / 1000 })
			p99 := over(g, func(l Line) float64 { return l.P99 / 1000 })
			if overload {
				fmt.Fprintf(w, "| %s | %d | %s | %s | %s | %.1f | %.1f [%.1f, %.1f] |\n", t, len(g),
					over(g, func(l Line) float64 { return l.Capacity }),
					over(g, func(l Line) float64 { return l.Good / l.Capacity }).percent(),
					over(g, func(l Line) float64 { return float64(l.Codes[502]+l.Codes[503]) / due(l) }).percent(),
					p50.med, p99.med, p99.min, p99.max)
				continue
			}
			attempts := "-"
			if a := over(g, func(l Line) float64 { return l.Attempts / float64(max(l.All, 1)) }); a.max > 0 {
				attempts = fmt.Sprintf("%.2f [%.2f, %.2f]", a.med, a.min, a.max)
			}
			fmt.Fprintf(w, "| %s | %d | %.0f | %s | %s | %.1f | %.1f [%.1f, %.1f] | %s |\n", t, len(g), over(g, due).med,
				over(g, func(l Line) float64 { return due(l) - float64(l.OK) }),
				over(g, func(l Line) float64 { return float64(l.OK) - l.inTime() }),
				p50.med, p99.med, p99.min, p99.max, attempts)
		}
	}
}

func main() {
	maxBusy := flag.Float64("max-busy", 10, "leave out runs that started with more CPU use by others, in percent")
	maxThrottled := flag.Float64("max-throttled", 20, "leave out runs that a CPU quota stopped for longer, in milliseconds")
	flag.Parse()
	var ls []Line
	for _, path := range flag.Args() {
		f, err := os.Open(path)
		if err != nil {
			log.Fatal(err)
		}
		l, err := read(f)
		f.Close()
		if err != nil {
			log.Fatalf("%s: %v", path, err)
		}
		ls = append(ls, l...)
	}
	good, dropped := valid(ls, *maxBusy, *maxThrottled)
	fmt.Printf("%d runs, %d left out because of other load or a CPU quota. Median [smallest, largest].\n", len(ls), dropped)
	i := slices.IndexFunc(good, func(l Line) bool { return l.Scenario != "" })
	if i < 0 {
		write(os.Stdout, good)
	} else {
		writeFaults(os.Stdout, good)
	}
}
