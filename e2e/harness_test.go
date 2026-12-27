// Package e2e drives the real ferry binary as a subprocess, with a real config
// file, in front of real backend processes. TestMain builds both binaries with
// go build into a temporary folder.
package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var binDir string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ferry-e2e-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	build := exec.Command("go", "build", "-o", dir+string(os.PathSeparator), "./cmd/ferry", "./bench/cmd/backend")
	build.Dir = ".." // the module root
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: go build failed:", err)
		return 1
	}
	binDir = dir
	return m.Run()
}

// logBuf collects the lines that a process writes and lets a test wait for one.
type logBuf struct {
	mu    sync.Mutex
	cond  *sync.Cond
	lines []string
	done  bool
}

func newLogBuf() *logBuf {
	l := &logBuf{}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *logBuf) consume(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l.mu.Lock()
		l.lines = append(l.lines, sc.Text())
		l.cond.Broadcast()
		l.mu.Unlock()
	}
	l.mu.Lock()
	l.done = true
	l.cond.Broadcast()
	l.mu.Unlock()
}

// count returns how many lines contain sub.
func (l *logBuf) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.countLocked(sub)
}

func (l *logBuf) countLocked(sub string) int {
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// waitCount waits until at least n lines contain sub.
func (l *logBuf) waitCount(t *testing.T, sub string, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() { l.mu.Lock(); l.cond.Broadcast(); l.mu.Unlock() })
	defer timer.Stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.countLocked(sub) < n {
		if l.done || time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lines with %q; log:\n%s", n, sub, strings.Join(l.lines, "\n"))
		}
		l.cond.Wait()
	}
}

// match waits for the first line that matches re and returns its first group.
func (l *logBuf) match(t *testing.T, re *regexp.Regexp, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() { l.mu.Lock(); l.cond.Broadcast(); l.mu.Unlock() })
	defer timer.Stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		for _, s := range l.lines {
			if m := re.FindStringSubmatch(s); m != nil {
				return m[1]
			}
		}
		if l.done || time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; log:\n%s", re, strings.Join(l.lines, "\n"))
		}
		l.cond.Wait()
	}
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// proc is a running subprocess.
type proc struct {
	cmd  *exec.Cmd
	addr string
	log  *logBuf
	exit chan error
}

var listenRe = regexp.MustCompile(`listening on (\S+)`)

// start runs bin with args, collecting stdout and stderr, and waits for the
// "listening on ADDR" line. The process is stopped when the test ends.
func start(t *testing.T, name string, env []string, args ...string) *proc {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, name), args...)
	cmd.Env = append(os.Environ(), env...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	p := &proc{cmd: cmd, log: newLogBuf(), exit: make(chan error, 1)}
	go p.log.consume(pr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.exit <- cmd.Wait(); pw.Close() }()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%s output:\n%s", name, p.log)
		}
		p.stop()
	})
	p.addr = p.log.match(t, listenRe, 10*time.Second)
	return p
}

// stop ends the process with SIGTERM, then SIGKILL after 5 seconds.
func (p *proc) stop() {
	if p.cmd.ProcessState != nil {
		return
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exit:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.exit
	}
}

// kill ends the process at once with SIGKILL, as a crash would.
func (p *proc) kill(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-p.exit
}

func startBackend(t *testing.T, name string, h2c bool) *proc {
	t.Helper()
	args := []string{"-addr", "127.0.0.1:0", "-name", name}
	if h2c {
		args = append(args, "-h2c")
	}
	return start(t, "backend", nil, args...)
}

// ferry is a running ferry process with its config file.
type ferry struct {
	*proc
	cfgPath string
}

// startFerry writes cfg to a file and starts ferry on it. env adds variables.
func startFerry(t *testing.T, cfg string, env ...string) *ferry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ferry.json")
	writeFile(t, path, cfg)
	p := start(t, "ferry", env, "-config", path)
	return &ferry{proc: p, cfgPath: path}
}

// writeFile replaces path atomically (write then rename), as a deploy tool
// should, so that a reload never reads a half-written file.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// reload writes cfg and sends SIGHUP to the ferry process.
func (f *ferry) reload(t *testing.T, cfg string) {
	t.Helper()
	writeFile(t, f.cfgPath, cfg)
	if err := f.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
}

var metricsRe = regexp.MustCompile(`metrics on (\S+)`)

// metrics reads the metrics page from the admin listener.
func (f *ferry) metrics(t *testing.T) string {
	t.Helper()
	code, body, _ := get(t, client(), "http://"+f.log.match(t, metricsRe, 5*time.Second)+"/metrics", nil)
	if code != 200 {
		t.Fatalf("metrics: status %d", code)
	}
	return body
}

func (f *ferry) url(path string) string { return "http://" + f.addr + path }

// get does one request and returns the status, body and headers.
func get(t *testing.T, c *http.Client, url string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b), resp.Header
}

// cfgJSON builds a config with one pool of backends and the given routes JSON.
func cfgJSON(extra string, backends []string, routes string) string {
	q := make([]string, len(backends))
	for i, b := range backends {
		q[i] = `"http://` + b + `"`
	}
	return `{"listen":"127.0.0.1:0","admin_listen":"127.0.0.1:0",` + extra + `"pools":{"p":{"backends":[` + strings.Join(q, ",") + `]}},"routes":` + routes + `}`
}
