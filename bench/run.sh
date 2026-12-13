#!/usr/bin/env bash
# Reproduces the ferry benchmark. Builds static linux/amd64 binaries, copies
# them to HOST:~/ferry-bench, runs every scenario RUNS times there with the
# backend, the proxy and the load generator pinned to separate cores, copies
# the raw results back to bench/results/<stamp>/ and writes report.md.
#
#   HOST=bench-host bench/run.sh            # HOST is an ssh host; defaults below
#   HOST=bench-host RUNS=5 DUR=10s bench/run.sh
#
# Core layout (AMD Ryzen 7 4800H, SMT pairs 0-1, 2-3, ...): physical core 0
# is left to the OS, cores 1-2 run the backend, cores 3-4 run the proxy under
# test, cores 5-7 run the load generator.
set -euo pipefail

HOST=${HOST:?set HOST to the ssh host of the benchmark machine}
RUNS=${RUNS:-5}
DUR=${DUR:-10s}
WARM=${WARM:-2s}
CONC=${CONC:-32}
RATE=${RATE:-5000}
RATE_CONC=${RATE_CONC:-64}
CPU_BACKEND=${CPU_BACKEND:-2-5}
CPU_PROXY=${CPU_PROXY:-6-9}
CPU_LOAD=${CPU_LOAD:-10-15}
# Before each run, wait until other processes use at most MAX_BUSY percent of
# all CPU time (up to MAX_WAIT seconds; load.log marks a run "noisy" if not).
MAX_BUSY=${MAX_BUSY:-5}
MAX_WAIT=${MAX_WAIT:-21600}

root=$(cd "$(dirname "$0")/.." && pwd)
stamp=$(date -u +%Y%m%dT%H%M%SZ)
out="$root/bench/results/$stamp"
bin=$(mktemp -d /tmp/ferry-bench-bin.XXXXXX)
trap 'rm -rf "$bin"' EXIT
mkdir -p "$out"

(cd "$root" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o "$bin/" \
  ./cmd/ferry ./bench/cmd/backend ./bench/cmd/tcprelay ./bench/cmd/loadgen)
cp "$root/bench/remote.sh" "$bin/"
ssh "$HOST" 'mkdir -p ~/ferry-bench'
scp -q "$bin"/* "$HOST":ferry-bench/

# shellcheck disable=SC2029 # the settings are meant to expand here, on the client
ssh "$HOST" "cd ~/ferry-bench && RUNS=$RUNS DUR=$DUR WARM=$WARM CONC=$CONC RATE=$RATE RATE_CONC=$RATE_CONC \
	CPU_BACKEND=$CPU_BACKEND CPU_PROXY=$CPU_PROXY CPU_LOAD=$CPU_LOAD MAX_BUSY=$MAX_BUSY MAX_WAIT=$MAX_WAIT bash remote.sh"
scp -q "$HOST":ferry-bench/out/results.jsonl "$HOST":ferry-bench/out/machine.txt "$HOST":ferry-bench/out/load.log "$out/"
(cd "$root" && go run ./bench/cmd/report -baseline direct "$out/results.jsonl") >"$out/report.md"
{
  echo
  echo '## Machine'
  echo '```'
  cat "$out/machine.txt"
  echo '```'
  echo "Runs marked noisy (other load above MAX_BUSY before the run): $(grep -c noisy "$out/load.log" || true)"
  echo "Settings: MAX_BUSY=$MAX_BUSY% MAX_WAIT=${MAX_WAIT}s RUNS=$RUNS DUR=$DUR WARM=$WARM CONC=$CONC RATE=$RATE RATE_CONC=$RATE_CONC backend CPUs $CPU_BACKEND, proxy CPUs $CPU_PROXY, load CPUs $CPU_LOAD"
} >>"$out/report.md"
echo "results in $out"
cat "$out/report.md"
