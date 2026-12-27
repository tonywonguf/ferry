package main

import (
	"strings"
	"testing"
)

const lines = `{"mode":"h1","target":"a","rate":100,"busy":2,"throttled_ms":0,"proxy_cpu_ms":50,"all":1000,"due":800,"ok":799,"rps":10,"p50_us":5}
{"mode":"h1","target":"a","rate":100,"busy":2,"throttled_ms":0,"proxy_cpu_ms":70,"all":1000,"due":800,"ok":800,"rps":30,"p50_us":7}
{"mode":"h1","target":"a","rate":0,"busy":2,"throttled_ms":0,"proxy_cpu_ms":0,"all":0,"due":1,"ok":1,"rps":99}
{"mode":"h1","target":"a","rate":100,"busy":50,"throttled_ms":0,"rps":1}
{"mode":"h1","target":"a","rate":100,"busy":1,"throttled_ms":900,"rps":1}
{"mode":"h1","target":"a","rate":100,"busy":2,"throttled_ms":0,"proxy_cpu_ms":60,"all":1000,"due":800,"ok":800,"rps":20,"p50_us":6}
`

func TestTable(t *testing.T) {
	ls, err := read(strings.NewReader(lines))
	if err != nil {
		t.Fatal(err)
	}
	good, dropped := valid(ls, 10, 20)
	if dropped != 2 || len(good) != 4 {
		t.Fatalf("dropped %d, kept %d", dropped, len(good))
	}
	var b strings.Builder
	write(&b, good)
	out := b.String()
	if !strings.Contains(out, "| a | 3 | 20 [10, 30] | 6 [5, 7] | 0 [0, 0] | 0 [0, 0] | 60 [50, 70] | 1 |") {
		t.Errorf("row is wrong:\n%s", out)
	}
	if strings.Index(out, "closed loop") > strings.Index(out, "100 requests per second") {
		t.Errorf("order is wrong:\n%s", out)
	}
	if _, err := read(strings.NewReader("{")); err == nil {
		t.Error("a broken line must be an error")
	}
}

const faults = `{"scenario":"kill","target":"a","all":120,"due":100,"ok":90,"good":8,"seconds":10,"p50_us":2000,"p99_us":9000,"attempts":180}
{"scenario":"overload x2","target":"a","capacity":1000,"due":20000,"ok":9900,"good":950,"seconds":10,"codes":{"200":9900,"503":10000,"502":100},"p50_us":2000,"p99_us":31000}
{"scenario":"kill","target":"b","all":120,"due":100,"ok":100,"good":10,"seconds":10,"p50_us":2000,"p99_us":9000}
`

func TestFaultTable(t *testing.T) {
	ls, err := read(strings.NewReader(faults))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeFaults(&b, ls)
	for _, want := range []string{
		"| a | 1 | 100 | 10 [10, 10] | 10 [10, 10] | 2.0 | 9.0 [9.0, 9.0] | 1.50 [1.50, 1.50] |",
		"| b | 1 | 100 | 0 [0, 0] | 0 [0, 0] | 2.0 | 9.0 [9.0, 9.0] | - |",
		"| a | 1 | 1000 [1000, 1000] | 95.0 [95.0, 95.0] | 50.5 [50.5, 50.5] | 2.0 | 31.0 [31.0, 31.0] |",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no line %s in\n%s", want, b.String())
		}
	}
}

func TestSpread(t *testing.T) {
	if s := spreadOf([]float64{4, 1, 3, 2}); s != (spread{2.5, 1, 4}) {
		t.Errorf("even count: %v", s)
	}
	if s := spreadOf(nil); s != (spread{}) {
		t.Errorf("no runs: %v", s)
	}
}
