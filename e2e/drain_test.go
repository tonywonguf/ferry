package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

const oneRoute = `[{"name":"r","path_prefix":"/","pool":"p"}]`

func host(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

// waitExit waits for the end of the process and returns its exit code.
func (p *proc) waitExit(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-p.exit:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(timeout):
		t.Fatalf("still running after %v", timeout)
		return -1
	}
}

// SIGTERM lets the requests in flight finish, takes no new connection, and
// ends with exit code 0.
func TestSIGTERMFinishesRequests(t *testing.T) {
	arrived, release := make(chan bool, 1), make(chan bool)
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		arrived <- true
		<-release
		io.WriteString(w, "second")
	}))
	defer be.Close()
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	type answer struct {
		body string
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		resp, err := client().Get(f.url("/"))
		if err != nil {
			got <- answer{"", err}
			return
		}
		b, err := io.ReadAll(resp.Body)
		got <- answer{string(b), err}
	}()
	<-arrived
	f.cmd.Process.Signal(syscall.SIGTERM)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c, err := net.Dial("tcp", f.addr)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("ferry still takes connections after SIGTERM")
		}
	}
	close(release)
	if a := <-got; a.err != nil || a.body != "first second" {
		t.Errorf("request in flight: %q, %v", a.body, a.err)
	}
	if code := f.waitExit(t, 5*time.Second); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}

// upgradeBackend answers an upgrade with 101 and then echoes each line.
func upgradeBackend(t *testing.T) *httptest.Server {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			fmt.Fprintf(w, "no upgrade, connection %q", r.Header.Get("Connection"))
			return
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", r.Header.Get("Upgrade"))
		for {
			l, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			fmt.Fprintf(c, "echo %s", l)
		}
	}))
	t.Cleanup(be.Close)
	return be
}

// openTunnel sends an upgrade request and returns the connection.
func openTunnel(t *testing.T, addr, proto string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(15 * time.Second))
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: a\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", proto)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, br, resp.StatusCode
}

func echo(c net.Conn, br *bufio.Reader, msg string) error {
	fmt.Fprintf(c, "%s\n", msg)
	l, err := br.ReadString('\n')
	if err == nil && l != "echo "+msg+"\n" {
		err = fmt.Errorf("got %q", l)
	}
	return err
}

// An open WebSocket works until the client closes it, and then ferry ends.
func TestSIGTERMKeepsWebSocket(t *testing.T) {
	be := upgradeBackend(t)
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	c, br, code := openTunnel(t, f.addr, "websocket")
	if code != 101 {
		t.Fatalf("status %d, want 101", code)
	}
	if err := echo(c, br, "before"); err != nil {
		t.Fatal(err)
	}
	f.cmd.Process.Signal(syscall.SIGTERM)
	f.log.waitCount(t, "stopping", 1, 5*time.Second)
	for i := range 10 {
		time.Sleep(100 * time.Millisecond)
		if err := echo(c, br, fmt.Sprint(i)); err != nil {
			t.Fatalf("message %d after SIGTERM: %v", i, err)
		}
	}
	c.Close()
	if code := f.waitExit(t, 5*time.Second); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}

// After 10 seconds ferry gives up on what is still open and says so.
func TestSIGTERMGivesUp(t *testing.T) {
	t.Parallel()
	be := upgradeBackend(t)
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	if _, _, code := openTunnel(t, f.addr, "websocket"); code != 101 {
		t.Fatalf("status %d, want 101", code)
	}
	start := time.Now()
	f.cmd.Process.Signal(syscall.SIGTERM)
	code := f.waitExit(t, 12*time.Second)
	if d := time.Since(start); d < 9*time.Second || code != 1 {
		t.Errorf("exit code %d after %v, want 1 after 10 s", code, d)
	}
}

// A second signal ends ferry at once.
func TestSIGTERMTwice(t *testing.T) {
	be := upgradeBackend(t)
	f := startFerry(t, cfgJSON(`"health":{"interval":"1h"},`, []string{host(be)}, oneRoute))
	openTunnel(t, f.addr, "websocket")
	f.cmd.Process.Signal(syscall.SIGTERM)
	f.log.waitCount(t, "stopping", 1, 5*time.Second)
	f.cmd.Process.Signal(syscall.SIGTERM)
	f.waitExit(t, time.Second)
}
