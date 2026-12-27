package e2e

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// grpcServer behaves as a real gRPC server: it speaks only HTTP/2 and answers
// 415 to everything that is not gRPC. status is the health status it reports.
func grpcServer(t *testing.T, status byte) *httptest.Server {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	be := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/grpc" || r.Method != "POST" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		if r.URL.Path == "/grpc.health.v1.Health/Check" && string(body) == "\x00\x00\x00\x00\x00" && r.Header.Get("Te") == "trailers" {
			w.Write([]byte{0, 0, 0, 0, 2, 8, status})
			w.Header().Set("Grpc-Status", "0")
			return
		}
		w.Header().Set("Grpc-Status", "12") // unimplemented
	}))
	be.Config.Protocols = &p
	be.Start()
	t.Cleanup(be.Close)
	return be
}

func TestHealthCheckKinds(t *testing.T) {
	const fast = `"health":{"interval":"20ms","timeout":"1s","down_after":1,"up_after":1},`
	grpcUp, grpcDown := grpcServer(t, 1), grpcServer(t, 2)
	gone := grpcServer(t, 1)
	gone.Close()
	pool := func(check, protocol, addr string) string {
		return strings.Replace(cfgJSON(fast, []string{addr}, oneRoute), `{"p":{`, `{"p":{"health_check":"`+check+`","protocol":"`+protocol+`",`, 1)
	}
	web := startBackend(t, "A", false)
	for _, tc := range []struct {
		name, cfg, want string // want is the log line of the change to down, or "" for up
	}{
		{"grpc serving", pool("grpc", "h2c", host(grpcUp)), ""},
		{"grpc not serving", pool("grpc", "h2c", host(grpcDown)), "health status 2"},
		{"http check of a grpc server", pool("http", "h2c", host(grpcUp)), `set health_check to "grpc"`},
		{"tcp", pool("tcp", "h2c", host(grpcDown)), ""},
		{"tcp, nobody listens", pool("tcp", "http1", host(gone)), "refused"},
		{"http", pool("http", "http1", web.addr), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFerry(t, tc.cfg)
			if tc.want != "" {
				f.log.waitCount(t, "is down", 1, 5*time.Second)
				if f.log.count(tc.want) == 0 {
					t.Errorf("the log does not say %q", tc.want)
				}
				return
			}
			time.Sleep(300 * time.Millisecond) // about 15 checks
			if n := f.log.count("is down"); n != 0 {
				t.Errorf("marked down %d times", n)
			}
		})
	}
}
