#!/bin/bash
# A full cache whose every file is held (#11, #18): an action whose input and output together are more
# than the cache holds. The worker has to keep the input while it stores the output. Buildfarm 2.18.1
# waits for room with no limit (CASFileCache.waitForLastUnreferencedEntry) until reportResultDeadline
# (60 s) puts the action back in the queue, which fails because its inputs are gone, so Bazel uploads
# them and runs it again: a 90 s loop. With buildfarm/patches the wait ends after spaceWaitDeadline
# (30 s) and the action fails with RESOURCE_EXHAUSTED. Needs Docker and bazelisk (as `bazel`).
#
#   test/full.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-full
# Seconds the build may take to fail: Bazel's start, the uploads, the action and the 30 s wait (40 s on
# an M-series Mac). One turn of the loop takes longer: the 60 s deadline and the requeue 30 s after it.
bound=90
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
export GROTZ_KEY
tmp=$(mktemp -d)
remove() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  rm -rf full
}
cleanup() {
  if [[ -n ${build:-} ]]; then kill "$build" 2> /dev/null || true; fi
  remove
  bazel --output_base="$tmp/base" shutdown 2> /dev/null || true
  chmod -R u+w "$tmp" 2> /dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$tmp/rc"

fail() {
  grep -v -E '^(Computing main repo mapping|Loading|Analyzing)' "$tmp/log" | tail -20 >&2 || true
  docker logs "$name" 2>&1 | grep -E 'WARNING|SEVERE|expireEntry|start: ' | cut -c1-300 | tail -30 >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
count() { docker logs "$name" 2>&1 | grep -c "$1" || true; }

remove
# A volume of 100 MiB, of which the cache keeps 70%: 73.4 MB.
docker run --detach --name "$name" --privileged --env GROTZ_KEY --cpuset-cpus=0 \
  --tmpfs /data:size=100m --publish 127.0.0.1:8084:8080 "$image" > /dev/null
for _ in {1..240}; do
  if [[ $(count "^start: ready") -gt 0 ]]; then break; fi
  sleep 0.5
done
[[ $(count "^start: ready") -gt 0 ]] || fail "not ready"

# The input, 20 MiB, is held while the action runs and while its output, 55 MiB, goes into the cache:
# 75.5 MiB, more than the cache. Bazel asks for inputs as executable files and uploads them as plain
# ones, so the cache has two copies of the input, and only the plain one can go.
mkdir full
head -c 20971520 /dev/urandom > full/a
echo 'genrule(name = "big", srcs = ["a"], outs = ["big.bin"], cmd = "cat $< > /dev/null && head -c 57671680 /dev/urandom > $@", tags = ["manual"])' \
  > full/BUILD.bazel

# One execution, without Bazel's retries: they would run it again, 6 times in all, each failing the
# same way.
start=$SECONDS
bazel --output_base="$tmp/base" --bazelrc="$tmp/rc" build --config="$arch" --remote_retries=0 \
  --remote_executor=grpc://localhost:8084 //full:big > "$tmp/log" 2>&1 &
build=$!
while kill -0 "$build" 2> /dev/null && [[ $((SECONDS - start)) -lt $bound ]]; do sleep 1; done
took=$((SECONDS - start))
if kill -0 "$build" 2> /dev/null; then
  fail "the action still waits after $took s ($(count 'expireEntry.*waiting') waits for room)"
fi
status=0
wait "$build" || status=$?
build=
[[ $(count 'expireEntry.*waiting') -gt 0 ]] || fail "the cache never waited for room, so nothing was tested"
[[ $status != 0 ]] || fail "the action that can't fit passed"
grep -q 'Resource Exhausted: The outputs could not be stored' "$tmp/log" ||
  fail "the build failed after $took s, but not with RESOURCE_EXHAUSTED for want of room"
[[ $(count 'Deadline expired') -eq 0 ]] || fail "the deadline, not the wait's limit, ended the wait"
echo "ok: an action that can't fit in the cache failed with RESOURCE_EXHAUSTED after $took s"
echo "PASSED"
