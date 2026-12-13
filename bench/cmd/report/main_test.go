package main

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

const sample = `{"scenario":"direct","run":1,"proto":"http1","concurrency":32,"rps":1000,"p50_us":100,"p99_us":300,"p999_us":500}
{"scenario":"ferry","run":1,"proto":"http1","concurrency":32,"rps":800,"p50_us":150,"p99_us":420,"p999_us":700,"errors":2}

{"scenario":"direct","run":2,"proto":"http1","concurrency":32,"rps":1200,"p50_us":110,"p99_us":320,"p999_us":510}
{"scenario":"ferry","run":2,"proto":"http1","concurrency":32,"rps":900,"p50_us":160,"p99_us":440,"p999_us":720}
{"scenario":"grpc","run":1,"proto":"h2c","grpc":true,"rate":5000,"concurrency":64,"rps":5000,"p50_us":200,"p99_us":900}
`

func TestSummarizeAndMarkdown(t *testing.T) {
	runs, err := Read(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 5 {
		t.Fatalf("runs = %d", len(runs))
	}
	rows := Summarize(runs, "direct")
	if len(rows) != 3 || rows[0].Scenario != "direct" || rows[1].Scenario != "ferry" || rows[2].Scenario != "grpc" {
		t.Fatalf("rows = %+v", rows)
	}
	f := rows[1]
	if f.N != 2 || f.Errors != 2 || f.RPS.Mean != 850 || f.P50.Mean != 155 || f.AddP50 != 50 || f.AddP99 != 120 {
		t.Errorf("ferry row = %+v", f)
	}
	if !rows[0].IsBase || rows[1].IsBase || rows[1].BaseName != "direct" {
		t.Error("baseline flag wrong")
	}
	if rows[2].HasBase || !math.IsNaN(rows[2].AddP50) {
		t.Errorf("grpc row has no same-mode baseline: %+v", rows[2])
	}
	if rows[2].Mode != "h2c grpc, open loop 5000 rps, c=64" || rows[0].Mode != "http1, closed loop c=32" {
		t.Errorf("modes = %q %q", rows[0].Mode, rows[2].Mode)
	}
	var b bytes.Buffer
	Markdown(&b, rows, "direct")
	out := b.String()
	for _, want := range []string{
		"| ferry | http1, closed loop c=32 | 2 | 850 ± 635 | 155 ± 64 | 430 ± 127 | 710 | +50 (vs direct) | +120 | 2 |",
		"| direct | http1, closed loop c=32 | 2 | 1100 ± 1271 | 105 ± 64 | 310 ± 127 | 505 | baseline | baseline | 0 |",
		"| grpc | h2c grpc, open loop 5000 rps, c=64 | 1 | 5000 | 200 | 900 | 0 | n/a | n/a | 0 |",
		"whose name starts with `direct`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown missing %q\n%s", want, out)
		}
	}
}

// Each mode compares with the baseline run of the same mode.
func TestBaselinePerMode(t *testing.T) {
	in := `{"scenario":"direct","run":1,"concurrency":32,"p50_us":100,"p99_us":300}
{"scenario":"direct@5k","run":1,"concurrency":64,"rate":5000,"p50_us":50,"p99_us":90}
{"scenario":"direct-grpc","run":1,"proto":"h2c","grpc":true,"concurrency":32,"p50_us":200,"p99_us":400}
{"scenario":"ferry","run":1,"concurrency":32,"p50_us":150,"p99_us":350}
{"scenario":"ferry@5k","run":1,"concurrency":64,"rate":5000,"p50_us":70,"p99_us":100}
{"scenario":"ferry-grpc","run":1,"proto":"h2c","grpc":true,"concurrency":32,"p50_us":260,"p99_us":500}`
	runs, err := Read(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][3]any{
		"ferry":      {"direct", 50.0, 50.0},
		"ferry@5k":   {"direct@5k", 20.0, 10.0},
		"ferry-grpc": {"direct-grpc", 60.0, 100.0},
	}
	for _, r := range Summarize(runs, "direct") {
		w, ok := want[r.Scenario]
		if !ok {
			if !r.IsBase {
				t.Errorf("%s should be its own baseline", r.Scenario)
			}
			continue
		}
		if r.BaseName != w[0] || r.AddP50 != w[1] || r.AddP99 != w[2] || r.IsBase {
			t.Errorf("%s: base %s +%v +%v, want %v", r.Scenario, r.BaseName, r.AddP50, r.AddP99, w)
		}
	}
}

func TestNoBaseline(t *testing.T) {
	runs, _ := Read(strings.NewReader(sample))
	rows := Summarize(runs, "")
	if rows[0].HasBase || !math.IsNaN(rows[1].AddP50) {
		t.Errorf("rows without baseline = %+v", rows[1])
	}
	var b bytes.Buffer
	Markdown(&b, rows, "")
	if !strings.Contains(b.String(), "| n/a | n/a |") || strings.Contains(b.String(), "difference of means") {
		t.Errorf("markdown = %s", b.String())
	}
}

func TestReadErrors(t *testing.T) {
	if _, err := Read(strings.NewReader("{bad")); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("bad json: %v", err)
	}
	if _, err := Read(strings.NewReader("\n{\"run\":1}")); err == nil || !strings.Contains(err.Error(), "line 2: no scenario") {
		t.Errorf("no scenario: %v", err)
	}
}
