#!/usr/bin/env bash
# Runs the throughput and latency benchmark on THIS machine and writes one
# JSON line per run to OUT/results.jsonl. Everything runs over loopback.
#
#   bench/suite.sh                      # build, then run with the defaults
#   PROXIES="ferry nginx" MODES=h1 RUNS=3 bench/suite.sh
#   FERRY_BINS="old=/path/a new=/path/b" bench/suite.sh   # compare builds
#   FERRY_BINS="ferry=/path/b ferry-full=/path/b" bench/suite.sh
#
# A build with a name that ends in -full runs with 3 backends, peak_ewma and
# max_inflight, so the price of these features shows.
#
# Needs: Linux, Go, openssl, taskset, and podman or docker for the reference
# proxies (official images nginx, haproxy, caddy).
#
# Cores: BACKEND_CPUS, PROXY_CPUS and LOAD_CPUS must not share a physical
# core. The defaults fit 8 cores with SMT pairs 0-1, 2-3, ... Core 0 stays
# free for the system. Each proxy gets one physical core (two threads).
#
# A run is only valid when nothing slowed it down from outside. Each line has
# "busy" (percent of CPU time other programs used just before) and
# "throttled_ms" (time that a CPU quota of our control group stopped us).
# "proxy_cpu_ms" is the CPU time of the proxy during warm-up and run.
# bench/cmd/table leaves out runs over the limits and says how many. A run that a
# quota stopped is done again, at most two times.
set -euo pipefail

BACKEND_CPUS=${BACKEND_CPUS:-2,4}
PROXY_CPUS=${PROXY_CPUS:-6,7}
LOAD_CPUS=${LOAD_CPUS:-10,12,14}
PROXY_THREADS=${PROXY_THREADS:-2}
LOAD_THREADS=${LOAD_THREADS:-2}
RUNS=${RUNS:-5}
FIRST=${FIRST:-1} # number of the first run, to add runs to an old OUT
DUR=${DUR:-5s}
WARM=${WARM:-1s}
MODES=${MODES:-h1 h2 grpc}
PROXIES=${PROXIES:-direct ferry nginx haproxy caddy}
RATES_h1=${RATES_h1:-0 1000 5000 10000 15000 20000}
RATES_h2=${RATES_h2:-0 1000 3000 5000 8000}
RATES_grpc=${RATES_grpc:-0 1000 3000 5000}
CONNS_h1=${CONNS_h1:-64}
CONNS_h2=${CONNS_h2:-32}
CONNS_grpc=${CONNS_grpc:-8}
MAX_BUSY=${MAX_BUSY:-5}   # start a run only when other load is at most this percent
MAX_WAIT=${MAX_WAIT:-600} # after this many seconds the run starts and is marked noisy
MIN_CPUS=${MIN_CPUS:-6}   # wait also while a CPU quota allows us fewer CPUs than this
P=${P:-187}               # port prefix
BIN=${BIN:-}
OUT=${OUT:-bench/results/$(date -u +%Y%m%dT%H%M%SZ)}
FERRY_BINS=${FERRY_BINS:-}

root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
work=$(mktemp -d)
engine=$(command -v podman || command -v docker || true)
declare -A procs # NAME-K -> the processes of that proxy, for the CPU time
pids=()
names=()
cleanup() {
	for n in "${names[@]}"; do "$engine" rm -f "$n" >/dev/null 2>&1 || true; done
	for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
	wait 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

if [ -z "$BIN" ]; then
	BIN=$work/bin
	(cd "$root" && CGO_ENABLED=0 go build -trimpath -o "$BIN/" ./cmd/ferry ./bench/cmd/...)
fi
[ -n "$FERRY_BINS" ] || FERRY_BINS="ferry=$BIN/ferry"

# Ports: P00 HTTP/1.1 backend, P01 gRPC backend. A proxy uses three ports:
# Px1 HTTP/1.1, Px2 HTTP/2 over TLS, Px3 gRPC over h2c.
B1=127.0.0.1:${P}00 BG=127.0.0.1:${P}01
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 \
	-subj /CN=localhost -addext subjectAltName=IP:127.0.0.1 \
	-keyout "$work/key.pem" -out "$work/cert.pem" 2>/dev/null
cat "$work/cert.pem" "$work/key.pem" > "$work/both.pem"
chmod 644 "$work"/*.pem; chmod 755 "$work"

run_on() { local cpus=$1; shift; taskset -c "$cpus" "$@" >> "$OUT/servers.log" 2>&1 & pids+=($!); }
# container NAME IMAGE ARGS...: host network, no seccomp filter (it would tax
# every system call of the reference proxies), pinned like the others.
container() {
	local short=$1 name=ferry-bench-$1-$$ image=$2; shift 2
	names+=("$name")
	taskset -c "$PROXY_CPUS" "$engine" run -d --name "$name" --network host --security-opt seccomp=unconfined \
		--ulimit nofile=65536:65536 -e GOMAXPROCS="$PROXY_THREADS" -v "$work:/bench:ro" "$image" "$@" >/dev/null
	sleep 1
	local pid; pid=$("$engine" inspect -f '{{.State.Pid}}' "$name")
	local all; all="$pid $(pgrep -P "$pid" | tr '\n' ' ' || true)"
	for p in $all; do taskset -acp "$PROXY_CPUS" "$p" >/dev/null; done
	for k in 1 2 3; do procs[$short-$k]=$all; done
}

# --- servers -----------------------------------------------------------------
# The ports 02 to 05 are more backends for the builds with -full.
for n in 0 2 4; do
	run_on "$BACKEND_CPUS" "$BIN/backend" -fast -addr "127.0.0.1:${P}0$n" -name hello-from-backend
	run_on "$BACKEND_CPUS" "$BIN/backend" -addr "127.0.0.1:${P}0$((n + 1))" -h2c -name hello-from-backend
done

declare -A port
port[direct]=direct
i=2
for spec in $FERRY_BINS; do
	name=${spec%%=*} bin=${spec#*=}
	[[ " $PROXIES " == *" $name "* ]] || PROXIES="$PROXIES $name"
	port[$name]=$P$i
	pool1="\"backends\":[\"http://$B1\"]" pool3="\"protocol\":\"h2c\",\"backends\":[\"http://$BG\"]"
	if [[ $name == *-full ]]; then
		more='"strategy":"peak_ewma","max_inflight":1000,'
		pool1="$more\"backends\":[\"http://$B1\",\"http://127.0.0.1:${P}02\",\"http://127.0.0.1:${P}04\"]"
		pool3="$more\"protocol\":\"h2c\",\"backends\":[\"http://$BG\",\"http://127.0.0.1:${P}03\",\"http://127.0.0.1:${P}05\"]"
	fi
	routes='"routes":[{"name":"r","path_prefix":"/","pool":"p"}]'
	echo "{\"listen\":\"127.0.0.1:$P${i}1\",\"pools\":{\"p\":{$pool1}},$routes}" > "$work/$name-1.json"
	echo "{\"listen\":\"127.0.0.1:$P${i}2\",\"tls\":{\"cert_file\":\"$work/cert.pem\",\"key_file\":\"$work/key.pem\"},\"pools\":{\"p\":{$pool1}},$routes}" > "$work/$name-2.json"
	echo "{\"listen\":\"127.0.0.1:$P${i}3\",\"h2c\":true,\"pools\":{\"p\":{$pool3}},$routes}" > "$work/$name-3.json"
	for k in 1 2 3; do
		run_on "$PROXY_CPUS" env GOMAXPROCS="$PROXY_THREADS" "$bin" -config "$work/$name-$k.json"
		procs[$name-$k]=$!
	done
	i=$((i + 1))
done
want() { [[ " $PROXIES " == *" $1 "* ]]; }
if want nginx; then
	port[nginx]=${P}7
	cat > "$work/nginx.conf" <<-N
	user root; worker_processes $PROXY_THREADS; worker_rlimit_nofile 65536; error_log stderr crit; pid /tmp/nginx.pid;
	events { worker_connections 4096; }
	http {
	  access_log off; keepalive_requests 1000000000; server_tokens off;
	  upstream b { server $B1; keepalive 64; keepalive_requests 1000000000; }
	  upstream g { server $BG; keepalive 64; keepalive_requests 1000000000; }
	  proxy_http_version 1.1; proxy_set_header Connection ""; proxy_set_header Host \$host;
	  proxy_set_header X-Forwarded-For \$proxy_add_x_forwarded_for;
	  server { listen 127.0.0.1:${P}71; location / { proxy_pass http://b; } }
	  server { listen 127.0.0.1:${P}72 ssl; http2 on; ssl_certificate /bench/cert.pem; ssl_certificate_key /bench/key.pem; location / { proxy_pass http://b; } }
	  server { listen 127.0.0.1:${P}73; http2 on; location / { grpc_pass grpc://g; } }
	}
	N
	container nginx docker.io/library/nginx:stable nginx -c /bench/nginx.conf -g 'daemon off;'
fi
if want haproxy; then
	port[haproxy]=${P}8
	cat > "$work/haproxy.cfg" <<-H
	global
	  nbthread $PROXY_THREADS
	  maxconn 4096
	defaults
	  mode http
	  option forwardfor
	  timeout connect 5s
	  timeout client 60s
	  timeout server 60s
	frontend f1
	  bind 127.0.0.1:${P}81
	  default_backend b
	frontend f2
	  bind 127.0.0.1:${P}82 ssl crt /bench/both.pem alpn h2,http/1.1
	  default_backend b
	frontend f3
	  bind 127.0.0.1:${P}83 proto h2
	  default_backend g
	backend b
	  server s $B1
	backend g
	  server s $BG proto h2
	H
	container haproxy docker.io/library/haproxy:lts haproxy -W -f /bench/haproxy.cfg
fi
if want caddy; then
	port[caddy]=${P}9
	cat > "$work/Caddyfile" <<-C
	{
	  admin off
	  auto_https off
	  persist_config off
	  servers 127.0.0.1:${P}93 {
	    protocols h1 h2c
	  }
	}
	http://127.0.0.1:${P}91 {
	  reverse_proxy $B1 {
	    transport http {
	      compression off
	      keepalive_idle_conns_per_host 64
	    }
	  }
	}
	https://127.0.0.1:${P}92 {
	  tls /bench/cert.pem /bench/key.pem
	  reverse_proxy $B1 {
	    transport http {
	      compression off
	      keepalive_idle_conns_per_host 64
	    }
	  }
	}
	http://127.0.0.1:${P}93 {
	  reverse_proxy h2c://$BG
	}
	C
	container caddy docker.io/library/caddy:2 caddy run --config /bench/Caddyfile --adapter caddyfile
fi
sleep 1

{
	lscpu | grep -E 'Model name|^CPU\(s\)|Thread|Core'
	echo "kernel: $(uname -r)"
	echo "clock source: $(cat /sys/devices/system/clocksource/clocksource0/current_clocksource)"
	echo "governor: $(cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo unknown)"
	echo "cores: backend $BACKEND_CPUS, proxy $PROXY_CPUS ($PROXY_THREADS threads), generator $LOAD_CPUS"
	for im in nginx:stable haproxy:lts caddy:2; do want "${im%%:*}" && "$engine" image inspect "docker.io/library/$im" -f "$im {{.Digest}} {{.Created}}"; done
	echo "ferry builds: $FERRY_BINS"
	echo "loadavg at start: $(cat /proc/loadavg)"
} >> "$OUT/machine.txt" || true

# --- load --------------------------------------------------------------------
# busy prints the percent of CPU time that was in use over one second. Between
# runs our own servers are idle, so this is the load of other programs.
busy() {
	local a b c d e f g h t1 i1 t2 i2
	read -r _ a b c d e f g h _ < /proc/stat; t1=$((a+b+c+d+e+f+g+h)); i1=$((d+e))
	sleep 1
	read -r _ a b c d e f g h _ < /proc/stat; t2=$((a+b+c+d+e+f+g+h)); i2=$((d+e))
	echo $(( 100 * ((t2-t1) - (i2-i1)) / (t2-t1) ))
}
# throttled prints how many microseconds the CPU quotas above this process
# have stopped it so far.
throttled() {
	local cg n sum=0
	cg=$(sed -n 's/^0:://p' /proc/self/cgroup)
	while [ -n "$cg" ] && [ "$cg" != / ]; do
		n=$(awk '/^throttled_usec/{print $2}' "/sys/fs/cgroup$cg/cpu.stat" 2>/dev/null || echo 0)
		sum=$((sum + ${n:-0})); cg=${cg%/*}
	done
	echo "$sum"
}
# allowed prints how many CPUs the quotas above this process allow.
allowed() {
	local cg q p min=999
	cg=$(sed -n 's/^0:://p' /proc/self/cgroup)
	while [ -n "$cg" ] && [ "$cg" != / ]; do
		read -r q p < "/sys/fs/cgroup$cg/cpu.max" 2>/dev/null || q=max
		if [ "$q" != max ] && [ $((q / p)) -lt "$min" ]; then min=$((q / p)); fi
		cg=${cg%/*}
	done
	echo "$min"
}
# cputime prints the CPU time in milliseconds that processes used so far.
cputime() {
	local p sum=0 a
	for p in "$@"; do
		read -r -a a < <(sed 's/.*) //' "/proc/$p/stat" 2>/dev/null) || continue
		sum=$((sum + a[11] + a[12]))
	done
	echo $((sum * 1000 / $(getconf CLK_TCK)))
}
one() { # PROXY MODE RATE RUN
	local _
	for _ in 1 2 3; do try "$@"; [ "$stopped" -gt 20 ] || return 0; done
}
try() {
	local proxy=$1 mode=$2 rate=$3 run=$4 waited=0 b t0 c0 k args addr line base=${port[$1]}
	while b=$(busy); { [ "$b" -gt "$MAX_BUSY" ] || [ "$(allowed)" -lt "$MIN_CPUS" ]; } && [ "$waited" -lt "$MAX_WAIT" ]; do sleep 4; waited=$((waited + 5)); done
	case $mode in
	h1) k=1; addr=$([ "$base" = direct ] && echo "$B1" || echo "127.0.0.1:${base}1"); args="-proto h1 -threads $LOAD_THREADS -conns $CONNS_h1" ;;
	h2) k=2; [ "$base" = direct ] && { stopped=0; return; }; addr=127.0.0.1:${base}2; args="-proto h2 -conns $CONNS_h2" ;;
	grpc) k=3; addr=$([ "$base" = direct ] && echo "$BG" || echo "127.0.0.1:${base}3"); args="-proto h2c -grpc -path /pkg.Echo/Say -conns $CONNS_grpc" ;;
	esac
	# shellcheck disable=SC2086
	t0=$(throttled) c0=$(cputime ${procs[$proxy-$k]:-})
	# shellcheck disable=SC2086
	line=$(taskset -c "$LOAD_CPUS" "$BIN/openload" -addr "$addr" $args -rate "$rate" -d "$DUR" -warmup "$WARM" \
		-seed "$run" -run "$run" -target "$proxy")
	stopped=$((($(throttled) - t0) / 1000))
	# shellcheck disable=SC2086
	echo "{\"mode\":\"$mode\",\"proxy_cpu_ms\":$(($(cputime ${procs[$proxy-$k]:-}) - c0)),\"busy\":$b,\"throttled_ms\":$stopped,${line#\{}" >> "$OUT/results.jsonl"
}
for run in $(seq "$FIRST" $((FIRST + RUNS - 1))); do
	for mode in $MODES; do
		rates=RATES_$mode
		for rate in ${!rates}; do
			for proxy in $PROXIES; do one "$proxy" "$mode" "$rate" "$run"; done
		done
	done
	echo "run $run done $(date -u +%T) loadavg $(cut -d' ' -f1-3 /proc/loadavg)" | tee -a "$OUT/machine.txt"
done
