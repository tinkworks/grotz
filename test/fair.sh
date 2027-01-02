#!/bin/bash
# Two tenants on one machine with GROTZ_FAIR=1 and 4 slots: one alone gets all four, and a small build
# that comes after another tenant's large one is done before it. First in, first out, it would be last.
# And the actions of a cancelled build, which Buildfarm goes on with, keep their slots.
# It compares order and slots, not seconds, so the number of cores doesn't matter.
# Needs Docker, bazelisk (as `bazel`), openssl and the tenants' keys of #70.
#
#   test/fair.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-fair
port=8091
work=$(mktemp -d)
project=$(cd "$(dirname "$0")/project" && pwd)

cleanup() {
  docker rm --force --volumes "$name" > /dev/null 2>&1 || true
  for base in "$work"/base-*; do
    if [[ -d $base ]]; then (cd "$project" && bazel --output_base="$base" shutdown) > /dev/null 2>&1 || true; fi
  done
  rm -rf "$project/fair_a" "$project/fair_b"
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  docker logs --tail 30 "$name" >&2 || true
  for log in "$work"/*.log; do
    echo "--- $log" >&2
    tail -15 "$log" >&2
  done
  echo "FAILED: $*" >&2
  exit 1
}

# targets TENANT PACKAGE SET COUNT [SECONDS]: COUNT actions of 5 s or SECONDS each, as //PACKAGE:SET.
targets() {
  local i
  for ((i = 0; i < $4; i++)); do
    cat <<BZ
genrule(
    name = "$3_$i",
    outs = ["$3_$i.txt"],
    cmd = "sleep ${5:-5}; echo $1 $3 $i > \$@",
    exec_properties = {"grotz-tenant": "$1"},
)
BZ
  done
  printf 'filegroup(name = "%s", srcs = [%s])\n' "$3" "$(for ((i = 0; i < $4; i++)); do printf '":%s_%d",' "$3" "$i"; done)"
}
mkdir -p "$project/fair_a" "$project/fair_b"
{ targets fair/a a warm 1; targets fair/a a large 24; targets fair/a a cancelled 4 8.5; targets fair/a a next 4 8.5; } > "$project/fair_a/BUILD.bazel"
{ targets fair/b b warm 1; targets fair/b b small 6; } > "$project/fair_b/BUILD.bazel"

GROTZ_KEY=$(openssl rand -hex 32)
GROTZ_ROOT=$(openssl rand -hex 32)
export GROTZ_KEY GROTZ_ROOT
docker rm --force --volumes "$name" > /dev/null 2>&1 || true
docker run --detach --name "$name" --privileged --env GROTZ_KEY --env GROTZ_ROOT \
  --env GROTZ_FAIR=1 --env GROTZ_FAIR_SLOTS=4 --tmpfs /data:size=2g \
  --publish "127.0.0.1:$port:8080" "$image" > /dev/null
ready() { docker logs "$name" 2>&1 | grep '^start: ready' > /dev/null; }
for _ in {1..240}; do
  if ready; then break; fi
  sleep 0.5
done
ready || fail "not ready"

# The keys go through files, not the command line, where other users could see them.
for t in a b; do
  key=$(printf 'grotz-key/v1/fair/%s' "$t" | openssl dgst -sha256 -hmac "$GROTZ_ROOT" | sed 's/.*= *//')
  printf 'common --remote_header=x-grotz-key=%s\ncommon --remote_header=x-grotz-tenant=fair/%s\n' \
    "$key" "$t" > "$work/$t.rc"
done
printf 'header = "x-grotz-key: %s"\n' "$GROTZ_KEY" > "$work/curl"

# build TENANT SET: builds //fair_TENANT:SET.
build() {
  (cd "$project" && exec bazel --output_base="$work/base-$1" --bazelrc="$work/$1.rc" build --config="$arch" \
    --remote_executor="grpc://localhost:$port" --jobs=50 "//fair_$1:$2") > "$work/$1-$2.log" 2>&1
}
# wait_held: until the slots are all taken and calls are held.
wait_held() {
  local metrics
  for _ in {1..240}; do
    metrics=$(curl -fsS --config "$work/curl" "http://localhost:$port/metrics/proxy" || true)
    if grep -qx 'grotz_execute_slots_taken 4' <<< "$metrics" && grep -q '^grotz_held_calls [1-9]' <<< "$metrics"; then
      return 0
    fi
    sleep 0.25
  done
  fail "no calls were held with all 4 slots taken: $metrics"
}

# Both have their toolchains and a running Bazel before the order counts.
build a warm || fail "tenant a can't build"
build b warm || fail "tenant b can't build"

# Nobody else builds, so this tenant alone has all four slots.
build a large &
large=$!
wait_held
build b small || fail "the small build failed"
kill -0 "$large" 2> /dev/null || fail "the small build waited for the large one that came before it"
# What the other had is the large build's again.
wait_held
wait "$large" || fail "the large build failed"

# at_work: how many actions of the two last builds run. Only the sleep itself has that argument.
at_work() {
  docker exec "$name" sh -c 'cat /proc/[0-9]*/cmdline 2> /dev/null' | tr '\0' '\n' | grep -cx '8\.5' || true
}
# With job control, the build is a process group of its own, and Ctrl-C reaches Bazel.
set -m
build a cancelled &
cancelled=$!
set +m
for _ in {1..120}; do
  n=$(at_work)
  if ((n == 4)); then break; fi
  sleep 0.25
done
((n == 4)) || fail "$n actions of 4 run"
kill -INT -- "-$cancelled"
if wait "$cancelled"; then fail "the build wasn't cancelled"; fi
n=$(at_work)
((n == 4)) || fail "$n actions of the cancelled build still run, not all 4"
build a next &
next=$!
most=0
while kill -0 "$next" 2> /dev/null; do
  n=$(at_work)
  if ((n > most)); then most=$n; fi
  sleep 0.1
done
wait "$next" || fail "the build after the cancelled one failed"
((most == 4)) || fail "$most actions ran at once on 4 slots"

echo "ok: a tenant alone had every slot, before and after a small build that overtook its large one; a cancelled build kept its slots"
