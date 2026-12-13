package metrics

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func render(r *Registry) string {
	var b strings.Builder
	r.WriteTo(&b)
	return b.String()
}

func TestRender(t *testing.T) {
	r := New()
	r.Observe("b", 200, 2*time.Millisecond)
	r.Observe("a", 429, 500*time.Microsecond) // exactly on the first bound
	r.Observe("a", 200, 20*time.Second)       // only in +Inf
	r.Observe("a", 200, 3*time.Millisecond)
	out := render(r)
	for _, want := range []string{
		"# TYPE ferry_requests_total counter\n",
		"# TYPE ferry_request_duration_seconds histogram\n",
		`ferry_requests_total{route="a",code="200"} 2` + "\n",
		`ferry_requests_total{route="a",code="429"} 1` + "\n",
		`ferry_requests_total{route="b",code="200"} 1` + "\n",
		`ferry_request_duration_seconds_bucket{route="a",le="0.0005"} 1` + "\n",
		`ferry_request_duration_seconds_bucket{route="a",le="0.005"} 2` + "\n",
		`ferry_request_duration_seconds_bucket{route="a",le="10"} 2` + "\n",
		`ferry_request_duration_seconds_bucket{route="a",le="+Inf"} 3` + "\n",
		`ferry_request_duration_seconds_count{route="a"} 3` + "\n",
		`ferry_request_duration_seconds_sum{route="a"} 20.0035` + "\n",
		`ferry_request_duration_seconds_bucket{route="b",le="0.0025"} 1` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Index(out, `route="a",code="200"`) > strings.Index(out, `route="b",code="200"`) {
		t.Error("output not sorted by route")
	}
	if strings.Index(out, `route="a",code="200"`) > strings.Index(out, `route="a",code="429"`) {
		t.Error("output not sorted by code")
	}
}

func TestEmptyAndEscape(t *testing.T) {
	r := New()
	if out := render(r); !strings.Contains(out, "# TYPE ferry_requests_total counter") || strings.Contains(out, "{") {
		t.Fatalf("empty render: %q", out)
	}
	r.Observe("we\"ird\\na\nme", 200, time.Millisecond)
	if out := render(r); !strings.Contains(out, `route="we\"ird\\na\nme"`) {
		t.Fatalf("label not escaped: %s", out)
	}
}

func TestServeHTTP(t *testing.T) {
	r := New()
	r.Observe("a", 200, time.Millisecond)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("code=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), `ferry_requests_total{route="a",code="200"} 1`) {
		t.Fatal(rec.Body.String())
	}
}

func TestConcurrent(t *testing.T) {
	r := New()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); r.Observe("a", 200, time.Millisecond) }()
		go func() { defer wg.Done(); render(r) }()
	}
	wg.Wait()
	if !strings.Contains(render(r), `ferry_requests_total{route="a",code="200"} 100`) {
		t.Fatal("lost updates")
	}
}
