#!/bin/bash
# A tenant over its hard limit (#90): its builds fail at once and say why, those that are in the cache still pass,
# and another tenant notices nothing. Also after a restart, because the machine sleeps several times a
# day. Needs tenants (GROTZ_ROOT, #70), Docker, curl, openssl and bazelisk (as `bazel`).
#
#   test/limits.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-limits
endpoint=localhost:8085
# Seconds a refused build may take, Bazel's start included. With an error that Bazel tries again, the
# flags below would make it minutes.
bound=40
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
GROTZ_ROOT=$(openssl rand -hex 32)
# In GB: each build below makes 3 MB, so the second one goes over the hard limit.
GROTZ_LIMITS=test/one=0.002:0.005
export GROTZ_KEY GROTZ_ROOT GROTZ_LIMITS
tmp=$(mktemp -d)
remove() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  docker volume rm "$name" > /dev/null 2>&1 || true
  rm -rf limits
}
cleanup() {
  remove
  bazel --output_base="$tmp/base" shutdown > /dev/null 2>&1 || true
  chmod -R u+w "$tmp" 2> /dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() {
  tail -30 "$tmp/log" >&2 2> /dev/null || true
  docker logs "$name" 2>&1 | grep -E 'WARNING|SEVERE|start: |proxy: ' | cut -c1-300 | tail -30 >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
count() { docker logs "$name" 2>&1 | grep -c "$1" || true; }
# ready N: it has started N times.
ready() {
  for _ in {1..240}; do
    if [[ $(count '^start: ready') -ge $1 ]]; then return; fi
    sleep 0.5
  done
  fail "not ready"
}

remove
# It must not start with a list it can't read.
if GROTZ_LIMITS='test/one=5' timeout 60 docker run --rm --privileged --env GROTZ_KEY --env GROTZ_LIMITS \
  "$image" > "$tmp/log" 2>&1; then
  fail "it started with a malformed GROTZ_LIMITS"
fi
grep -q 'GROTZ_LIMITS: entry 1' "$tmp/log" || fail "it ended for another reason"

docker run --detach --name "$name" --privileged --env GROTZ_KEY --env GROTZ_ROOT --env GROTZ_LIMITS \
  --volume "$name:/data" --stop-timeout 120 --publish 127.0.0.1:8085:8080 "$image" > /dev/null
ready 1

# The targets are made here and gone at the end. Each one's output is new, so nothing but this run's
# cache can have it.
platform=linux_x86_64
if [[ $arch == arm64 ]]; then platform=linux_arm64; fi
mkdir limits
{
  for tenant in one two; do
    echo "platform(name = \"$tenant\", parents = [\"@toolchains_buildbuddy//platforms:$platform\"], exec_properties = {\"grotz-tenant\": \"test/$tenant\"})"
  done
  for target in first second third fourth; do
    echo "genrule(name = \"$target\", outs = [\"$target.bin\"], cmd = \": $RANDOM && head -c 3000000 /dev/urandom > \$@\", tags = [\"manual\"])"
  done
} > limits/BUILD.bazel

# build TENANT TARGET [FLAG...]: with nothing in Bazel's own cache. The key goes through a file, not the
# command line.
build() {
  local key
  key=$(printf 'grotz-key/v1/test/%s' "$1" | openssl dgst -sha256 -hmac "$GROTZ_ROOT" | sed 's/.* //')
  printf 'common --remote_header=x-grotz-tenant=test/%s\ncommon --remote_header=x-grotz-key=%s\n' "$1" "$key" > "$tmp/rc"
  bazel --output_base="$tmp/base" clean > /dev/null 2>&1
  bazel --output_base="$tmp/base" --bazelrc="$tmp/rc" build --config="$arch" --platforms="//limits:$1" \
    --extra_execution_platforms="//limits:$1" --remote_retries=12 --remote_retry_max_delay=20s \
    --remote_executor="grpc://$endpoint" "${@:3}" "//limits:$2" > "$tmp/log" 2>&1
}
over='PERMISSION_DENIED: grotz: test/one is over its storage limit'
# refused TARGET: it fails at once, and says why.
refused() {
  local start=$SECONDS took
  if build one "$1"; then fail "$1 was built over the limit"; fi
  took=$((SECONDS - start))
  grep -q "$over" "$tmp/log" || fail "$1 failed for another reason"
  [[ $took -lt $bound ]] || fail "the refusal took $took s"
  echo "ok: refused after $took s: $(grep -o 'grotz: test/one is over.*' "$tmp/log" | head -1)"
}
# cached TARGET: it passes, and nothing runs.
cached() {
  build one "$1" || fail "$1, which is in the cache, was refused"
  grep -Eq 'processes?: .*1 remote cache hit' "$tmp/log" || fail "$1 didn't come from the cache"
}

build one first || fail "a build under the limit"
[[ $(count 'limits: test/one .* over its soft limit') == 1 ]] || fail "no line for the soft limit"
build one second || fail "a build over the soft limit"
[[ $(count 'limits: test/one .* over its hard limit') == 1 ]] || fail "no line for the hard limit"

refused third
cached first
cached second
build one fourth --remote_executor= --remote_cache="grpc://$endpoint" --spawn_strategy=local ||
  fail "a local build was refused, not only its upload"
grep -q "$over" "$tmp/log" || fail "no warning that the result isn't stored"
echo "ok: what is in the cache, and a local build, pass"

build two third || fail "another tenant's build"
if grep -q PERMISSION_DENIED "$tmp/log"; then fail "another tenant was refused something"; fi
echo "ok: another tenant builds on"

metrics=$(curl -fsS --max-time 60 -H "x-grotz-key: $GROTZ_KEY" "http://$endpoint/metrics/proxy")
grep -Eq '^grotz_tenant_refused_calls_total\{tenant="test/one"\} [1-9]' <<< "$metrics" || fail "the refusals aren't in the metrics"
grep -Eq '^grotz_tenant_output_bytes\{tenant="test/two"\} [3-9][0-9]{6}$' <<< "$metrics" || fail "the outputs aren't in the metrics"

docker stop "$name" > /dev/null
docker start "$name" > /dev/null
ready 2
refused third
cached first
[[ $(count 'limits: test/one') == 2 ]] || fail "more than one line for a limit"
echo "ok: the same after a restart"
echo "PASSED"
