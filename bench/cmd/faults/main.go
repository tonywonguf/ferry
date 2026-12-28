// Command faults measures how a proxy behaves when something breaks. It starts
// real processes: backends that it can break, and the proxy under test. The
// load is open loop, so the clients do not slow down with the proxy.
//
//	faults -proxy ./ferry   -backend ./backend -scenario kill,overload
//	faults -proxy haproxy   -backend ./backend          (official container)
//	faults -proxy nginx     -backend ./backend          (official container)
//
// It prints one JSON line per run. After 3 s of load (1 s of it is warm-up and
// is not counted) something breaks:
//
//	kill      3 backends, one gets SIGKILL
//	killpost  the same with POST requests, which must not be sent twice
//	hang      3 backends, one gets SIGSTOP: it takes requests and is silent
//	fail500   4 backends, one answers 500 in no time
//	outage    3 backends, all of them reset each request
//
// Other scenarios:
//
//	slow      4 backends, one needs 100 ms and not 2 ms
//	overload  2 backends with 8 workers and exponential service times (mean
//	          5 ms). The capacity is measured first with a closed loop. Then
//	          the load goes from 0.7 to 3 times of it
//	reload    2 backends, one is dead; 100 reloads in 5 s
//
// Like bench/suite.sh, each line has "busy" (percent of CPU time that other
// programs used just before the run) and "throttled_ms" (time that a CPU quota
// of our control group stopped us).
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tonywonguf/ferry/bench/openloop"
)

var (
	proxy      = flag.String("proxy", "", "ferry binary under test, or haproxy or nginx")
	backendBin = flag.String("backend", "", "backend binary")
	label      = flag.String("label", "ferry", "name of the proxy in the output")
	scenario   = flag.String("scenario", "kill,killpost,hang,slow,fail500,outage,overload,reload", "scenarios to run")
	strategy   = flag.String("strategy", "least_requests", "strategy of the pool")
	extra      = flag.String("pool", "", "more pool settings of ferry as JSON members")
	limit      = flag.Int("limit", 0, "requests at a time for each backend, for haproxy and nginx (0 = no limit)")
	queue      = flag.Duration("queue", 100*time.Millisecond, "haproxy: how long a request can wait in the line")
	runs       = flag.Int("runs", 1, "runs per scenario")
	first      = flag.Int("first", 1, "number of the first run")
	proxyCPUs  = flag.String("proxy-cpus", "", "taskset list for the proxy")
	otherCPUs  = flag.String("backend-cpus", "", "taskset list for the backends")
	maxBusy    = flag.Int("max-busy", 5, "wait until other programs use at most this percent of the CPU")
	minCPUs    = flag.Int("min-cpus", 6, "wait also while a CPU quota allows us fewer CPUs than this")
	maxWait    = flag.Duration("max-wait", 2*time.Minute, "after this time the run starts anyway")
	dir        string
)

// start runs a program on the given CPUs.
func start(cpus, bin string, args ...string) (*exec.Cmd, io.Reader) {
	if cpus != "" {
		args = append([]string{"-c", cpus, bin}, args...)
		bin = "taskset"
	}
	cmd := exec.Command(bin, args...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		log.Fatal(err)
	}
	return cmd, pr
}

// listening waits for the line "listening on ADDR" and returns ADDR.
func listening(what string, r io.Reader) string {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if _, a, ok := strings.Cut(sc.Text(), "listening on "); ok {
			go io.Copy(io.Discard, r)
			return strings.Fields(a)[0]
		}
	}
	log.Fatalf("%s ended early", what)
	return ""
}

type cluster struct {
	backends []*exec.Cmd
	urls     []string // host:port of each backend
	proxy    *exec.Cmd
	addr     string
	stop     func()
}

// setup runs one backend for each argument list and the proxy in front of them.
func setup(backends ...[]string) *cluster {
	c := &cluster{}
	for _, args := range backends {
		p, out := start(*otherCPUs, *backendBin, args...)
		c.backends = append(c.backends, p)
		c.urls = append(c.urls, listening("backend", out))
	}
	stopProxy := func() {}
	switch *proxy {
	case "haproxy", "nginx":
		c.addr, stopProxy = container(*proxy, c.urls)
	default:
		path := filepath.Join(dir, "ferry.json")
		if err := os.WriteFile(path, []byte(ferryConfig(c.urls)), 0o600); err != nil {
			log.Fatal(err)
		}
		var out io.Reader
		c.proxy, out = start(*proxyCPUs, *proxy, "-config", path)
		c.addr = listening("ferry", out)
		stopProxy = func() { c.proxy.Process.Kill(); c.proxy.Wait() }
	}
	c.stop = func() {
		stopProxy()
		for _, b := range c.backends {
			b.Process.Kill()
			b.Wait()
		}
	}
	return c
}

func ferryConfig(backends []string) string {
	members := ""
	if *extra != "" {
		members = "," + *extra
	}
	return fmt.Sprintf(`{"listen":"127.0.0.1:0","health":{"path":"/healthz"},"pools":{"p":{"strategy":%q,"backends":["http://%s"]%s}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}`,
		*strategy, strings.Join(backends, `","http://`), members)
}

// The reference proxies get the features that match ferry: least connections,
// a limit for each backend, a retry on another backend for requests that are
// safe to repeat, health checks every 2 s (HAProxy; the free nginx has no
// active checks and marks a backend down by its errors), and a line (HAProxy,
// -queue; the free nginx has no line).
func haproxyConfig(port string, backends []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `global
  nbthread 2
  maxconn 20000
defaults
  mode http
  option forwardfor
  timeout connect 1s
  timeout client 60s
  timeout server 30s
  timeout queue %dms
frontend f
  bind 127.0.0.1:%s
  default_backend b
backend b
  balance leastconn
  option httpchk GET /healthz
  retries 2
  option redispatch 1
  retry-on conn-failure empty-response
  http-request disable-l7-retry if METH_POST
  default-server check inter 2s fall 3 rise 2 observe layer4 error-limit 5 on-error mark-down
`, queue.Milliseconds(), port)
	for i, a := range backends {
		fmt.Fprintf(&b, "  server s%d %s", i, a)
		if *limit > 0 {
			fmt.Fprintf(&b, " maxconn %d", *limit)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func nginxConfig(port string, backends []string) string {
	var b strings.Builder
	b.WriteString(`user root; worker_processes 2; worker_rlimit_nofile 65536; error_log stderr crit; pid /tmp/nginx.pid;
events { worker_connections 20000; }
http {
  access_log off; keepalive_requests 1000000000;
  upstream b { zone b 256k; least_conn; keepalive 64; keepalive_requests 1000000000;
`)
	for _, a := range backends {
		fmt.Fprintf(&b, "    server %s max_fails=5 fail_timeout=10s", a)
		if *limit > 0 {
			fmt.Fprintf(&b, " max_conns=%d", *limit)
		}
		b.WriteString(";\n")
	}
	fmt.Fprintf(&b, `  }
  proxy_http_version 1.1; proxy_set_header Connection ""; proxy_set_header Host $host;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_connect_timeout 1s; proxy_read_timeout 30s; proxy_next_upstream error; proxy_next_upstream_tries 3;
  server { listen 127.0.0.1:%s; location / { proxy_pass http://b; } }
}
`, port)
	return b.String()
}

// container starts the official image of a reference proxy.
func container(name string, backends []string) (addr string, stop func()) {
	engine := "podman"
	if _, err := exec.LookPath(engine); err != nil {
		engine = "docker"
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	addr = l.Addr().String()
	l.Close()
	_, port, _ := net.SplitHostPort(addr)
	conf, image, args := haproxyConfig(port, backends), "docker.io/library/haproxy:lts", []string{"haproxy", "-W", "-f", "/bench/proxy.conf"}
	if name == "nginx" {
		conf, image, args = nginxConfig(port, backends), "docker.io/library/nginx:stable", []string{"nginx", "-c", "/bench/proxy.conf", "-g", "daemon off;"}
	}
	if err := os.WriteFile(filepath.Join(dir, "proxy.conf"), []byte(conf), 0o644); err != nil {
		log.Fatal(err)
	}
	id := fmt.Sprintf("ferry-faults-%d", os.Getpid())
	run := append([]string{"run", "-d", "--rm", "--name", id, "--network", "host", "--security-opt", "seccomp=unconfined",
		"--ulimit", "nofile=65536:65536", "-v", dir + ":/bench:ro", image}, args...)
	if out, err := exec.Command(engine, run...).CombinedOutput(); err != nil {
		log.Fatalf("%s: %v\n%s", name, err, out)
	}
	stop = func() { exec.Command(engine, "rm", "-f", "-t", "0", id).Run() }
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			pin(engine, id)
			return addr, stop
		}
		time.Sleep(50 * time.Millisecond)
	}
	out, _ := exec.Command(engine, "logs", id).CombinedOutput()
	stop()
	log.Fatalf("%s does not listen:\n%s", name, out)
	return "", nil
}

// pin puts all processes of a container on the CPUs of the proxy.
func pin(engine, id string) {
	if *proxyCPUs == "" {
		return
	}
	out, err := exec.Command(engine, "top", id, "hpid").Output()
	if err != nil {
		log.Fatal(err)
	}
	for _, pid := range strings.Fields(string(out))[1:] {
		if err := exec.Command("taskset", "-acp", *proxyCPUs, pid).Run(); err != nil {
			log.Fatalf("taskset %s: %v", pid, err)
		}
	}
}

func be(workers int, service time.Duration, more ...string) []string {
	return append([]string{"-name", "hello", "-workers", fmt.Sprint(workers), "-service", service.String()}, more...)
}

// line is one line of the output.
type line struct {
	Scenario  string  `json:"scenario"`
	Target    string  `json:"target"`
	Run       int     `json:"run"`
	Busy      int     `json:"busy"`
	Throttled int     `json:"throttled_ms"`
	Capacity  float64 `json:"capacity,omitempty"` // overload: requests per second in a closed loop
	Attempts  int     `json:"attempts,omitempty"` // outage: requests that the backends got
	*openloop.Result
}

func load(c *cluster, rate float64, d time.Duration, conns, run int, body string) line {
	var l line
	for t := time.Now(); ; {
		if l.Busy = busy(); (l.Busy <= *maxBusy && allowed() >= *minCPUs) || time.Since(t) > *maxWait {
			break
		}
		time.Sleep(4 * time.Second)
	}
	before := throttled()
	r, err := openloop.RunH1(openloop.Config{Addr: c.addr, Path: "/", Proto: "h1", Conns: conns, Threads: 2, Body: body,
		Rate: rate, Warmup: time.Second, Duration: d, Grace: 2 * time.Second, SLO: 100 * time.Millisecond, Seed: uint64(run)})
	if err != nil {
		log.Fatal(err)
	}
	l.Throttled, l.Result, l.Target, l.Run = (throttled()-before)/1000, r, *label, run
	return l
}

// print writes the line. It reports whether the run was good: when a quota
// stopped us, main runs the scenario again.
func (l line) print(name string) bool {
	l.Scenario = name
	json.NewEncoder(os.Stdout).Encode(l)
	return l.Throttled <= 20
}

// breakLater sends sig to each backend after 3 s of load. The load begins
// after the wait for a quiet machine, so it watches the count of requests.
func (c *cluster) breakLater(sig syscall.Signal, backends ...*exec.Cmd) {
	go func() {
		for c.count(0) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(3 * time.Second)
		for _, b := range backends {
			b.Process.Signal(sig)
		}
	}()
}

// count asks a backend how many requests it got.
func (c *cluster) count(i int) int {
	resp, err := http.Get("http://" + c.urls[i] + "/count")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	n, _ := strconv.Atoi(string(b))
	return n
}

func broken(run int, name string) bool {
	ms := 2 * time.Millisecond
	var c *cluster
	switch name {
	case "fail500":
		c = setup(be(0, ms), be(0, ms, "-bad", "500"), be(0, ms), be(0, ms))
		c.breakLater(syscall.SIGUSR1, c.backends[1])
	case "outage":
		reset := be(0, ms, "-bad", "reset")
		c = setup(reset, reset, reset)
		c.breakLater(syscall.SIGUSR1, c.backends...)
	case "hang":
		c = setup(be(0, ms), be(0, ms), be(0, ms))
		c.breakLater(syscall.SIGSTOP, c.backends[1])
	default:
		c = setup(be(0, ms), be(0, ms), be(0, ms))
		c.breakLater(syscall.SIGKILL, c.backends[1])
	}
	defer c.stop()
	body := ""
	if name == "killpost" {
		body = "x=1"
	}
	l := load(c, 5000, 12*time.Second, 1000, run, body)
	if name == "outage" {
		for i := range c.backends {
			l.Attempts += c.count(i)
		}
	}
	return l.print(name)
}

func slow(run int) bool {
	fast := be(0, 2*time.Millisecond)
	c := setup(fast, fast, be(0, 100*time.Millisecond), fast)
	defer c.stop()
	return load(c, 1000, 8*time.Second, 512, run, "").print("slow")
}

// overload measures what the two backends can do with 16 clients that wait for
// each answer (one per worker, so no line forms), then sends factor times it.
func overload(run int, factor float64) bool {
	b := be(8, 5*time.Millisecond, "-exp")
	c := setup(b, b)
	defer c.stop()
	capacity, err := openloop.RunH1(openloop.Config{Addr: c.addr, Path: "/", Conns: 16, Threads: 2, Warmup: time.Second, Duration: 3 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	l := load(c, factor*capacity.RPS, 8*time.Second, 4000, run, "")
	l.Capacity = capacity.RPS
	return l.print(fmt.Sprintf("overload x%g", factor))
}

func reload(run int) bool {
	c := setup(be(0, 2*time.Millisecond), be(0, 2*time.Millisecond))
	defer c.stop()
	if c.proxy == nil {
		return true // a reload of the others starts new processes, that is another test
	}
	c.backends[1].Process.Signal(syscall.SIGKILL)
	time.Sleep(8 * time.Second) // the health checks need up to 3 x 2 s
	go func() {
		for c.count(0) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Second)
		for range 100 {
			c.proxy.Process.Signal(syscall.SIGHUP)
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return load(c, 5000, 7*time.Second, 1000, run, "").print("reload")
}

// busy returns the percent of CPU time in use over one second.
func busy() int {
	read := func() (total, idle int) {
		b, _ := os.ReadFile("/proc/stat")
		first, _, _ := strings.Cut(string(b), "\n")
		for i, f := range strings.Fields(first)[1:9] {
			n, _ := strconv.Atoi(f)
			total += n
			if i == 3 || i == 4 {
				idle += n
			}
		}
		return
	}
	t1, i1 := read()
	time.Sleep(time.Second)
	t2, i2 := read()
	return 100 * ((t2 - t1) - (i2 - i1)) / max(t2-t1, 1)
}

// groups calls f with the directory of each control group above this process.
func groups(f func(dir string)) {
	b, _ := os.ReadFile("/proc/self/cgroup")
	_, group, _ := strings.Cut(strings.TrimSpace(string(b)), "0::")
	for ; len(group) > 1; group = filepath.Dir(group) {
		f("/sys/fs/cgroup" + group)
	}
}

// allowed returns how many CPUs the quotas of our control groups allow.
func allowed() int {
	n := 999
	groups(func(dir string) {
		b, _ := os.ReadFile(dir + "/cpu.max")
		if f := strings.Fields(string(b)); len(f) == 2 && f[0] != "max" {
			quota, _ := strconv.Atoi(f[0])
			period, _ := strconv.Atoi(f[1])
			n = min(n, quota/max(period, 1))
		}
	})
	return n
}

// throttled returns how many microseconds the CPU quotas of the control groups
// above this process have stopped it so far.
func throttled() (sum int) {
	groups(func(dir string) {
		stat, _ := os.ReadFile(dir + "/cpu.stat")
		if _, rest, ok := strings.Cut(string(stat), "throttled_usec "); ok {
			n, _ := strconv.Atoi(strings.Fields(rest)[0])
			sum += n
		}
	})
	return sum
}

// again runs a scenario until a run is good, at most three times.
func again(f func() bool) {
	for range 3 {
		if f() {
			return
		}
	}
}

func main() {
	flag.Parse()
	var err error
	if dir, err = os.MkdirTemp("", "ferry-faults-"); err != nil {
		log.Fatal(err)
	}
	os.Chmod(dir, 0o755) // the user of the container must read it
	defer os.RemoveAll(dir)
	for run := *first; run < *first+*runs; run++ {
		for s := range strings.SplitSeq(*scenario, ",") {
			switch s {
			case "kill", "killpost", "hang", "fail500", "outage":
				again(func() bool { return broken(run, s) })
			case "slow":
				again(func() bool { return slow(run) })
			case "overload":
				for _, f := range []float64{0.7, 0.9, 1.5, 2, 3} {
					again(func() bool { return overload(run, f) })
				}
			case "reload":
				again(func() bool { return reload(run) })
			default:
				log.Fatalf("unknown scenario %q", s)
			}
		}
	}
}
