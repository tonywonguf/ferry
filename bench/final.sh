#!/usr/bin/env bash
# The measurement behind the numbers in README: five rounds, and in each round
# every proxy goes through every test, so a slow drift of the machine hits all
# of them. Needs the binaries openload, backend, faults, and two builds of
# ferry (ferry-old, ferry-new) in BIN. Results go to OUT.
#
#   BIN=~/bin OUT=~/out bench/final.sh
#
# LOCK, when set, is a file that other benchmarks on the machine also lock.
set -euo pipefail
cd "$(dirname "$0")"
BIN=${BIN:?} OUT=${OUT:?} ROUNDS=${ROUNDS:-1 2 3 4 5}
export MAX_WAIT=${MAX_WAIT:-300} MIN_CPUS=${MIN_CPUS:-5}
ulimit -n 65536
mkdir -p "$OUT"
one_at_a_time() { if [ -n "${LOCK:-}" ]; then flock "$LOCK" "$@"; else "$@"; fi; }
for r in $ROUNDS; do
	one_at_a_time env BIN="$BIN" OUT="$OUT" RUNS=1 FIRST="$r" DUR=4s MAX_BUSY=8 \
		FERRY_BINS="old=$BIN/ferry-old new=$BIN/ferry-new new-full=$BIN/ferry-new" \
		PROXIES="direct old new new-full nginx haproxy caddy" \
		RATES_h1="0 1000 5000 8000 10000" RATES_h2="0 1000 3000" RATES_grpc="0 1000 3000" ./suite.sh
	faults() { # LABEL PROXY SCENARIOS MORE...
		local label=$1 proxy=$2 scenarios=$3; shift 3
		one_at_a_time taskset -c 10,12,14 "$BIN/faults" -label "$label" -proxy "$proxy" -scenario "$scenarios" -first "$r" \
			-backend "$BIN/backend" -proxy-cpus 6,7 -backend-cpus 2-5 -max-busy 8 -max-wait "${MAX_WAIT}s" -min-cpus "$MIN_CPUS" "$@" >> "$OUT/faults.jsonl"
	}
	all=kill,killpost,hang,slow,fail500,outage,overload
	faults old "$BIN/ferry-old" $all,reload
	faults "old, round robin" "$BIN/ferry-old" kill,killpost,reload -strategy round_robin
	faults new "$BIN/ferry-new" $all,reload -strategy peak_ewma -pool '"max_inflight":24'
	faults "new, no limit" "$BIN/ferry-new" $all # least_requests, as old
	faults haproxy haproxy $all -limit 24
	# With a line of 100 ms each answer of HAProxy in an overload is a little late
	# for our limit of 100 ms. This is HAProxy with a better value.
	faults "haproxy, 20 ms line" haproxy overload -limit 24 -queue 20ms
	faults nginx nginx $all -limit 24
done
echo "all rounds done"
