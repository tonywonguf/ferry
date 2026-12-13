#!/usr/bin/env bash
# Runs on the benchmark host from ~/ferry-bench (copied there by run.sh).
set -euo pipefail
cd "$(dirname "$0")"
rm -rf out && mkdir -p out
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done; wait 2>/dev/null || true; }
trap cleanup EXIT

{
	lscpu | grep -E 'Model name|^CPU\(s\)|Thread|Core'
	echo "nproc: $(nproc)"
	echo "kernel: $(uname -r)"
	echo "go binaries: static, GOOS=linux GOARCH=amd64 CGO_ENABLED=0"
	echo "governor: $(cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo unknown)"
	echo "load at start: $(cat /proc/loadavg)"
} > out/machine.txt

B=127.0.0.1:18080 R=127.0.0.1:18081 F=127.0.0.1:18082 FJ=127.0.0.1:18083 FH=127.0.0.1:18084
SECRET=bench-secret-not-sensitive
cat > out/ferry.json <<JSON
{"listen":"$F","pools":{"p":{"backends":["http://$B"]}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}
JSON
cat > out/ferry-jwt.json <<JSON
{"listen":"$FJ","pools":{"p":{"backends":["http://$B"]}},
 "routes":[{"name":"r","path_prefix":"/","pool":"p","auth":{"type":"jwt","secret_env":"BENCH_SECRET"},
            "rate_limit":{"rate":10000000,"burst":10000000}}]}
JSON
cat > out/ferry-h2c.json <<JSON
{"listen":"$FH","h2c":true,"pools":{"p":{"protocol":"h2c","backends":["http://$B"]}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}
JSON

taskset -c "$CPU_BACKEND" ./backend -addr "$B" -h2c -name hello-from-backend > out/backend.log 2>&1 & pids+=($!)
taskset -c "$CPU_PROXY" ./tcprelay -addr "$R" -target "$B" > out/relay.log 2>&1 & pids+=($!)
taskset -c "$CPU_PROXY" ./ferry -config out/ferry.json > out/ferry.log 2>&1 & pids+=($!)
BENCH_SECRET=$SECRET taskset -c "$CPU_PROXY" ./ferry -config out/ferry-jwt.json > out/ferry-jwt.log 2>&1 & pids+=($!)
taskset -c "$CPU_PROXY" ./ferry -config out/ferry-h2c.json > out/ferry-h2c.log 2>&1 & pids+=($!)
sleep 1

# busy prints the percent of all CPU time that was not idle over one second.
# Between runs our own processes are idle, so this is the load of others.
busy() {
	local a b c d e f g h t1 i1 t2 i2
	read -r _ a b c d e f g h _ < /proc/stat; t1=$((a+b+c+d+e+f+g+h)); i1=$((d+e))
	sleep 1
	read -r _ a b c d e f g h _ < /proc/stat; t2=$((a+b+c+d+e+f+g+h)); i2=$((d+e))
	echo $(( 100 * ((t2-t1) - (i2-i1)) / (t2-t1) ))
}
# wait_quiet waits until busy is at most MAX_BUSY percent, for up to MAX_WAIT
# seconds, and prints the last value ("noisy" when it gave up).
MAX_BUSY=${MAX_BUSY:-5}
MAX_WAIT=${MAX_WAIT:-21600}
wait_quiet() {
	local waited=0 b
	while :; do
		b=$(busy)
		if [ "$b" -le "$MAX_BUSY" ]; then echo "busy ${b}%"; return; fi
		if [ "$waited" -ge "$MAX_WAIT" ]; then echo "busy ${b}% noisy"; return; fi
		sleep 9; waited=$((waited + 10))
	done
}

# name|url|extra loadgen flags
scenarios=(
	"direct|http://$B/|"
	"tcp-relay|http://$R/|"
	"ferry|http://$F/|"
	"ferry-jwt-rl|http://$FJ/|-jwt-secret $SECRET"
	"direct-h2c-grpc|http://$B/pkg.Echo/Say|-proto h2c -grpc"
	"ferry-h2c-grpc|http://$FH/pkg.Echo/Say|-proto h2c -grpc"
)
for run in $(seq 1 "$RUNS"); do
	for s in "${scenarios[@]}"; do
		IFS='|' read -r name url extra <<<"$s"
		for mode in closed open; do
			if [ "$mode" = closed ]; then
				label=$name; flags="-c $CONC"
			else
				label="$name@${RATE}rps"; flags="-c $RATE_CONC -rate $RATE"
			fi
			q=$(wait_quiet)
			echo "$(date -u +%T) run $run $label before: $q, loadavg $(cut -d' ' -f1-3 /proc/loadavg)" >> out/load.log
			# shellcheck disable=SC2086
			taskset -c "$CPU_LOAD" ./loadgen -url "$url" -d "$DUR" -warmup "$WARM" $flags $extra \
				-scenario "$label" -run "$run" >> out/results.jsonl
			echo "$(date -u +%T) run $run $label after: loadavg $(cut -d' ' -f1-3 /proc/loadavg)" >> out/load.log
		done
	done
done
echo "load at end: $(cat /proc/loadavg)" >> out/machine.txt
