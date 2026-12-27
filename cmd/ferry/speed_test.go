package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"

	"github.com/tonywonguf/ferry/internal/config"
)

func TestTuneGC(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(100))
	t.Setenv("GOGC", "")
	tuneGC()
	if got := debug.SetGCPercent(100); got != 400 {
		t.Errorf("GOGC is not set: the target is %d, want 400", got)
	}
	t.Setenv("GOGC", "100")
	tuneGC()
	if got := debug.SetGCPercent(100); got != 100 {
		t.Errorf("GOGC is set: the target is %d, want 100", got)
	}
}

// testProxy is a ferry with one pool in front of h.
func testProxy(t testing.TB, h http.HandlerFunc) *httptest.Server {
	be := httptest.NewServer(h)
	t.Cleanup(be.Close)
	u, _ := url.Parse(be.URL)
	s, err := NewServer(&config.Config{
		Pools:  map[string]config.Pool{"p": {Backends: []string{u.String()}}},
		Routes: []config.Route{{Name: "r", PathPrefix: "/", Pool: "p"}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(s)
	t.Cleanup(front.Close)
	return front
}

// Answers that share buffers must not get parts of each other.
func TestSharedBuffersKeepAnswersApart(t *testing.T) {
	front := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte(r.URL.Path[1:]), 50_000)) // more than one buffer
	})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for range 30 {
				resp, err := http.Get(front.URL + "/" + string(rune('a'+i)))
				if err != nil {
					t.Error(err)
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || !bytes.Equal(b, bytes.Repeat([]byte{byte('a' + i)}, 50_000)) {
					t.Errorf("answer %d is wrong: %d bytes, %v", i, len(b), err)
				}
			}
		})
	}
	wg.Wait()
}

// Without the pool each answer costs more than 32 KiB.
func TestAnswerUsesNoNewBuffer(t *testing.T) {
	front := testProxy(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	get := func() {
		resp, err := http.Get(front.URL)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	get()
	const n = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range n {
		get()
	}
	runtime.ReadMemStats(&after)
	if each := (after.TotalAlloc - before.TotalAlloc) / n; each > 30<<10 {
		t.Errorf("%d bytes for each request with client and backend, want less than one buffer", each)
	}
}
