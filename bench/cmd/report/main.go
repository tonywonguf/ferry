// Command report reads loadgen JSON lines (one run per line) and prints a
// Markdown table: per scenario the mean and 95 percent confidence interval of
// RPS, p50 and p99 over the runs, plus the p50 and p99 added over the
// baseline scenario of the same mode (same protocol, loop type, rate and
// concurrency).
//
//	report -baseline direct results/*.jsonl
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"strings"

	"github.com/tonywonguf/ferry/bench/stats"
)

// Run is the part of a loadgen output line that the report reads.
type Run struct {
	Scenario    string  `json:"scenario"`
	Run         int     `json:"run"`
	Proto       string  `json:"proto"`
	GRPC        bool    `json:"grpc"`
	Concurrency int     `json:"concurrency"`
	Rate        float64 `json:"rate"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	RPS         float64 `json:"rps"`
	P50         float64 `json:"p50_us"`
	P90         float64 `json:"p90_us"`
	P99         float64 `json:"p99_us"`
	P999        float64 `json:"p999_us"`
}

// Row is the summary of one scenario.
type Row struct {
	Scenario        string
	Mode            string
	N               int
	Errors          int64
	RPS, P50, P99   stats.Summary
	P90, P999       stats.Summary
	AddP50, AddP99  float64 // mean difference to the baseline, NaN without one
	HasBase, IsBase bool
	BaseName        string // the baseline scenario of this row
}

// Read parses JSON lines. Blank lines are skipped.
func Read(r io.Reader) ([]Run, error) {
	var out []Run
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for line := 1; sc.Scan(); line++ {
		s := strings.TrimSpace(sc.Text())
		if s == "" {
			continue
		}
		var x Run
		if err := json.Unmarshal([]byte(s), &x); err != nil {
			return nil, fmt.Errorf("line %d: %v", line, err)
		}
		if x.Scenario == "" {
			return nil, fmt.Errorf("line %d: no scenario", line)
		}
		out = append(out, x)
	}
	return out, sc.Err()
}

func mode(r Run) string {
	m := r.Proto
	if m == "" {
		m = "http1"
	}
	if r.GRPC {
		m += " grpc"
	}
	if r.Rate > 0 {
		return fmt.Sprintf("%s, open loop %g rps, c=%d", m, r.Rate, r.Concurrency)
	}
	return fmt.Sprintf("%s, closed loop c=%d", m, r.Concurrency)
}

// Summarize groups runs by scenario in order of first appearance.
func Summarize(runs []Run, baseline string) []Row {
	var order []string
	groups := map[string][]Run{}
	for _, r := range runs {
		if _, ok := groups[r.Scenario]; !ok {
			order = append(order, r.Scenario)
		}
		groups[r.Scenario] = append(groups[r.Scenario], r)
	}
	pick := func(rs []Run, f func(Run) float64) stats.Summary {
		xs := make([]float64, len(rs))
		for i, r := range rs {
			xs[i] = f(r)
		}
		return stats.Summarize(xs)
	}
	rows := make([]Row, 0, len(order))
	for _, name := range order {
		rs := groups[name]
		row := Row{Scenario: name, Mode: mode(rs[0]), N: len(rs), AddP50: math.NaN(), AddP99: math.NaN()}
		for _, r := range rs {
			row.Errors += r.Errors
		}
		row.RPS = pick(rs, func(r Run) float64 { return r.RPS })
		row.P50 = pick(rs, func(r Run) float64 { return r.P50 })
		row.P90 = pick(rs, func(r Run) float64 { return r.P90 })
		row.P99 = pick(rs, func(r Run) float64 { return r.P99 })
		row.P999 = pick(rs, func(r Run) float64 { return r.P999 })
		rows = append(rows, row)
	}
	// The baseline of a row is the first row with the same mode whose name
	// starts with the baseline prefix, so open-loop rows compare with the
	// open-loop direct run and gRPC rows with the direct gRPC run.
	if baseline != "" {
		for i := range rows {
			for j := range rows {
				b := &rows[j]
				if b.Mode != rows[i].Mode || !strings.HasPrefix(b.Scenario, baseline) {
					continue
				}
				rows[i].HasBase = true
				rows[i].IsBase = i == j
				rows[i].BaseName = b.Scenario
				rows[i].AddP50 = rows[i].P50.Mean - b.P50.Mean
				rows[i].AddP99 = rows[i].P99.Mean - b.P99.Mean
				break
			}
		}
	}
	return rows
}

func ci(s stats.Summary, digits int) string {
	if math.IsNaN(s.CI95) {
		return fmt.Sprintf("%.*f", digits, s.Mean)
	}
	return fmt.Sprintf("%.*f ± %.*f", digits, s.Mean, digits, s.CI95)
}

// Markdown renders the rows as a table. Latencies are in microseconds.
func Markdown(w io.Writer, rows []Row, baseline string) {
	fmt.Fprintf(w, "| scenario | mode | runs | RPS | p50 µs | p99 µs | p99.9 µs | added p50 µs | added p99 µs | errors |\n")
	fmt.Fprintf(w, "|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		add50, add99 := "n/a", "n/a"
		if r.HasBase && !r.IsBase {
			add50 = fmt.Sprintf("%+.0f (vs %s)", r.AddP50, r.BaseName)
			add99 = fmt.Sprintf("%+.0f", r.AddP99)
		} else if r.IsBase {
			add50, add99 = "baseline", "baseline"
		}
		fmt.Fprintf(w, "| %s | %s | %d | %s | %s | %s | %.0f | %s | %s | %d |\n",
			r.Scenario, r.Mode, r.N, ci(r.RPS, 0), ci(r.P50, 0), ci(r.P99, 0), r.P999.Mean, add50, add99, r.Errors)
	}
	if baseline != "" {
		fmt.Fprintf(w, "\nValues are mean ± half width of the 95%% confidence interval (Student t) over the runs. Added latency is the difference of means to the scenario with the same mode whose name starts with `%s`.\n", baseline)
	}
}

func main() {
	baseline := flag.String("baseline", "", "scenario that added latency is measured against")
	flag.Parse()
	var runs []Run
	for _, path := range flag.Args() {
		f, err := os.Open(path)
		if err != nil {
			log.Fatal(err)
		}
		rs, err := Read(f)
		f.Close()
		if err != nil {
			log.Fatalf("%s: %v", path, err)
		}
		runs = append(runs, rs...)
	}
	if len(runs) == 0 {
		log.Fatal("no runs")
	}
	Markdown(os.Stdout, Summarize(runs, *baseline), *baseline)
}
