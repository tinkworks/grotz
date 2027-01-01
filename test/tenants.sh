#!/bin/bash
# Two tenants on one machine (#70): each has its own key and its own part of the action cache, and neither
# can write into the other's. They share the files, and no action can change one of those. Needs Docker, curl,
# openssl and bazelisk (as `bazel`).
#
#   test/tenants.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-tenants
endpoint=localhost:8083
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
GROTZ_ROOT=$(openssl rand -hex 32)
GROTZ_REVOKED=test/gone,test/rotated=1
export GROTZ_KEY GROTZ_ROOT GROTZ_REVOKED
tmp=$(mktemp -d)
cleanup() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  docker volume rm "$name" > /dev/null 2>&1 || true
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

# key TENANT [GENERATION]: as the README derives it.
key() {
  printf 'grotz-key/v1/%s%s' "$1" "${2:+#$2}" | openssl dgst -sha256 -hmac "$GROTZ_ROOT" | sed 's/.* //'
}

# Protocol buffers in hex: a number, a text, and a field of either kind.
varint() {
  local n=$1
  while ((n > 127)); do
    printf '%02x' $((n & 127 | 128))
    n=$((n >> 7))
  done
  printf '%02x' "$n"
}
text() { printf '%s' "$1" | od -An -v -tx1 | tr -d ' \n'; }
bytes_field() { printf '%s%s%s' "$(varint $(($1 << 3 | 2)))" "$(varint $((${#2} / 2)))" "$2"; }
number_field() { printf '%s%s' "$(varint $(($1 << 3)))" "$(varint "$2")"; }
# shellcheck disable=SC2001 # & in a replacement means different things to different versions of bash
raw() { printf '%b' "$(sed 's/../\\x&/g' <<< "$1")"; }
digest() { bytes_field 1 "$(text "${1%/*}")"; number_field 2 "${1#*/}"; }

# call TENANT KEY METHOD MESSAGE: the gRPC status. The tenant - is none. The answer goes to $tmp/answer.
call() {
  local header=(-H "x-grotz-key: $2")
  if [[ $1 != - ]]; then header+=(-H "x-grotz-tenant: $1"); fi
  raw "00$(printf '%08x' $((${#4} / 2)))$4" |
    curl -sS --max-time 60 --http2-prior-knowledge -o "$tmp/answer" -D - -X POST --data-binary @- \
      -H 'content-type: application/grpc' -H 'te: trailers' "${header[@]}" "http://$endpoint/$3" |
    tr -d '\r' | sed -n 's/^grpc-status: //p'
}
# expect STATUS WHAT TENANT KEY METHOD MESSAGE
expect() {
  local got
  got=$(call "${@:3}")
  [[ $got == "$1" ]] || fail "$2: status ${got:-none}, not $1"
}
# action [TENANT]: an Action in hex. Nothing has to be able to run it.
action() {
  local some properties=
  some=$(digest "$(printf '%064d' 1)/1")
  if [[ $# -gt 0 ]]; then
    properties=$(bytes_field 10 "$(bytes_field 1 "$(bytes_field 1 "$(text grotz-tenant)")$(bytes_field 2 "$(text "$1")")")")
  fi
  printf '%s%s%s' "$(bytes_field 1 "$some")" "$(bytes_field 2 "$some")" "$properties"
}
blob_digest() { printf '%s/%s' "$(raw "$1" | openssl dgst -sha256 -r | cut -c1-64)" $((${#1} / 2)); }

reapi=build.bazel.remote.execution.v2
# upload TENANT KEY BLOB
upload() {
  expect 0 "an upload by $1" "$1" "$2" google.bytestream.ByteStream/Write \
    "$(bytes_field 1 "$(text "uploads/00000000-0000-4000-8000-000000000000/blobs/$(blob_digest "$3")")")$(number_field 3 1)$(bytes_field 10 "$3")"
}
# execute, update and lookup: STATUS WHAT TENANT KEY DIGEST
execute() { expect "$1" "Execute, $2" "$3" "$4" "$reapi.Execution/Execute" "$(bytes_field 6 "$(digest "$5")")"; }
update() {
  expect "$1" "UpdateActionResult, $2" "$3" "$4" "$reapi.ActionCache/UpdateActionResult" \
    "$(bytes_field 2 "$(digest "$5")")$(bytes_field 3 "$(bytes_field 5 "$(text out)")")"
}
lookup() { expect "$1" "GetActionResult, $2" "$3" "$4" "$reapi.ActionCache/GetActionResult" "$(bytes_field 2 "$(digest "$5")")"; }

# It must not start with a list it can't read.
if GROTZ_REVOKED='test/gone test/other' timeout 60 docker run --rm --privileged --env GROTZ_KEY \
  --env GROTZ_ROOT --env GROTZ_REVOKED "$image" > "$tmp/log" 2>&1; then
  fail "it started with a malformed GROTZ_REVOKED"
fi
grep -q 'GROTZ_REVOKED: entry 1' "$tmp/log" || fail "it ended for another reason"

# wait_ready COUNT: until the machine has been ready COUNT times.
wait_ready() {
  for _ in {1..240}; do
    if [[ $(docker logs "$name" 2>&1 | grep -c '^start: ready') -ge $1 ]]; then return 0; fi
    sleep 0.5
  done
  fail "not ready"
}
docker rm --force "$name" > /dev/null 2>&1 || true
docker volume rm "$name" > /dev/null 2>&1 || true
docker run --detach --name "$name" --privileged --env GROTZ_KEY --env GROTZ_ROOT --env GROTZ_REVOKED \
  --mount "type=volume,src=$name,dst=/data" --stop-timeout 120 --publish 127.0.0.1:8083:8080 "$image" > /dev/null
wait_ready 1

one=$(key test/one)
two=$(key test/two)
capabilities=$reapi.Capabilities/GetCapabilities
expect 0 "a tenant" test/one "$one" $capabilities ''
expect 0 "the shared key" - "$GROTZ_KEY" $capabilities ''
expect 0 "the next key of a rotated tenant" test/rotated "$(key test/rotated 1)" $capabilities ''
expect 16 "the old key of a rotated tenant" test/rotated "$(key test/rotated)" $capabilities ''
expect 16 "a revoked tenant" test/gone "$(key test/gone)" $capabilities ''
expect 16 "another tenant's key" test/two "$one" $capabilities ''
expect 16 "the shared key with a tenant's name" test/one "$GROTZ_KEY" $capabilities ''
expect 16 "a tenant's key without its name" - "$one" $capabilities ''
expect 16 "an invalid name" test "$(key test)" $capabilities ''
expect 7 "the list of operations" test/one "$one" google.longrunning.Operations/ListOperations ''
for path in metrics metrics/worker metrics/proxy records records/threads; do
  code=$(curl -sS --max-time 60 -o /dev/null -w '%{http_code}' -H 'x-grotz-tenant: test/one' -H "x-grotz-key: $one" "http://$endpoint/$path")
  [[ $code == 403 ]] || fail "/$path for a tenant: $code"
done
curl -fsS --max-time 60 -o /dev/null -H "x-grotz-key: $GROTZ_KEY" "http://$endpoint/metrics" || fail "/metrics for the shared key"
echo "ok: keys"

theirs=$(action test/one)
plain=$(action)
d=$(blob_digest "$theirs")
update 9 "an action nobody uploaded" test/one "$one" "$d"
execute 9 "an action nobody uploaded" test/one "$one" "$d"
# Anybody may store the Action itself: the files are shared.
upload test/two "$two" "$theirs"
upload - "$GROTZ_KEY" "$plain"
for caller in "test/two $two" "- $GROTZ_KEY"; do
  read -r tenant secret <<< "$caller"
  update 7 "of another tenant's action by $tenant" "$tenant" "$secret" "$d"
  execute 7 "of another tenant's action by $tenant" "$tenant" "$secret" "$d"
done
lookup 5 "after the refused writes" test/one "$one" "$d"
update 0 "of its own action" test/one "$one" "$d"
lookup 0 "of its own action" test/one "$one" "$d"
update 7 "of an action without a tenant" test/one "$one" "$(blob_digest "$plain")"
update 0 "of an action without a tenant by the shared key" - "$GROTZ_KEY" "$(blob_digest "$plain")"
echo "ok: refused cross-tenant writes"

# bazel_as KEY_OF PLATFORM_OF ARGS...: a build with one tenant's key and one tenant's platform. The key goes
# through a file, not the command line.
bazel_as() {
  printf 'common --remote_header=x-grotz-tenant=test/%s\ncommon --remote_header=x-grotz-key=%s\n' \
    "$1" "$(key "test/$1")" > "$tmp/rc"
  bazel --output_base="$tmp/base" --bazelrc="$tmp/rc" build --config="$arch" --config="tenant-$2-$arch" "${@:3}" > "$tmp/log" 2>&1
}
clean() { bazel --output_base="$tmp/base" clean > /dev/null 2>&1; }
remote=(--remote_executor="grpc://$endpoint" //:greeting_test //:tools)
hits='processes?: .*[0-9]+ remote cache hit'
ran='processes?: (.* )?[0-9]+ remote[,.]'
source=$(openssl dgst -sha256 -r greeting.cc | cut -c1-64)
copies() { docker exec "$name" find /data/worker/cache -name "$source*" | wc -l | tr -d ' '; }

bazel_as one one "${remote[@]}" || fail "the first tenant's build"
grep -Eq "$ran" "$tmp/log" || fail "nothing ran remotely"
stored=$(copies)
[[ $stored -gt 0 ]] || fail "the source isn't where the worker keeps its files"
clean
bazel_as two two "${remote[@]}" || fail "the second tenant's build"
if grep -Eq "$hits" "$tmp/log"; then fail "the second tenant got the first one's results"; fi
[[ $(copies) == "$stored" ]] || fail "the source is stored for each tenant"
for tenant in one two; do
  clean
  bazel_as "$tenant" "$tenant" "${remote[@]}" || fail "the build of $tenant again"
  grep -Eq "$hits" "$tmp/log" || fail "$tenant has no cache hits"
  if grep -Eq "$ran" "$tmp/log"; then fail "something of $tenant ran again"; fi
done
clean
if bazel_as two one "${remote[@]}" --noremote_accept_cached; then fail "a tenant ran another one's actions"; fi
grep -q 'must have the property grotz-tenant=test/two' "$tmp/log" || fail "it failed for another reason"
echo "ok: each tenant's results are its own, and the source is stored once"

# Bazel uploads the Action before a result it has made itself, so these are accepted too.
local=(--remote_cache="grpc://$endpoint" --spawn_strategy=local //:climb)
clean
bazel_as one one "${local[@]}" || fail "a local build"
if grep -q PERMISSION_DENIED "$tmp/log"; then fail "its result was refused"; fi
clean
bazel_as one one "${local[@]}" || fail "the local build again"
grep -Eq "$hits" "$tmp/log" || fail "a result made locally wasn't stored"
clean
bazel_as two two "${local[@]}" || fail "the second tenant's local build"
if grep -Eq "$hits" "$tmp/log"; then fail "the second tenant got a result the first one made locally"; fi
echo "ok: results made locally"

# Actions made by hand, by test/one. Names and paths that the Remote Execution API doesn't allow are refused.
# The worker's own files are checked at the end.
file() { bytes_field 1 "$(bytes_field 1 "$1")$(bytes_field 2 "$(digest "$2")")"; }
directory() { bytes_field 2 "$(bytes_field 1 "$1")$(bytes_field 2 "$(digest "$2")")"; }
symlink() { bytes_field 3 "$(bytes_field 1 "$1")$(bytes_field 2 "$2")"; }
shell() { printf '%s%s%s' "$(bytes_field 1 "$(text /bin/sh)")" "$(bytes_field 1 "$(text -c)")" "$(bytes_field 1 "$(text "$1")")"; }
# property NAME VALUE: of a platform.
property() { bytes_field 1 "$(bytes_field 1 "$(text "$1")")$(bytes_field 2 "$(text "$2")")"; }
# run ROOT COMMAND: executes them.
run() {
  local action
  action=$(bytes_field 1 "$(digest "$(blob_digest "$2")")")$(bytes_field 2 "$(digest "$(blob_digest "$1")")")
  action+=$(bytes_field 10 "$(property grotz-tenant test/one)")
  if [[ -n $1 ]]; then upload test/one "$one" "$1"; fi
  upload test/one "$one" "$2"
  upload test/one "$one" "$action"
  execute 0 "an action made by hand" test/one "$one" "$(blob_digest "$action")"
}
# refused WHAT WHY ROOT COMMAND: the answer names the reason, so it isn't only that something is missing.
refused() {
  run "$3" "$4"
  grep -aq "is invalid: .*$2" "$tmp/answer" || fail "$1 was not refused"
}
content=$(text content)
upload test/one "$one" "$content"
blob=$(blob_digest "$content")
empty=$(blob_digest '')
inner=$(file "$(text f)" "$blob")
upload test/one "$one" "$inner"
true=$(shell true)
for bad in "$(text ../escaped)" "$(text /data/worker/escaped)" "$(text ..)" "$(text .)" '' "$(text escaped)00"; do
  refused "a file's name ($bad)" "a name" "$(file "$bad" "$blob")" "$true"
  refused "a directory's name ($bad)" "a name" "$(directory "$bad" "$(blob_digest "$inner")")" "$true"
  refused "a symlink's name ($bad)" "a name" "$(symlink "$bad" "$(text f)")" "$true"
done
linked=$(directory "$(text external)" "$(blob_digest "$(file "$(text ../escaped)" "$blob")")")
upload test/one "$one" "$(file "$(text ../escaped)" "$blob")"
refused "a name further down" "a name" "$linked" "$true"
refused "a name that is there twice" "same file name" "$(symlink "$(text d)" "$(text ..)")$(directory "$(text d)" "$empty")" "$true"
refused "a hash that isn't one" "a digest" "$(file "$(text f)" "$(printf '%064d' 0 | tr 0 .)/7")" "$true"
# A whole directory of the cache, with a size that isn't its own.
repository=$(directory "$(text repo)" "$(blob_digest "$inner")")
short=$(directory "$(text repo)" "$(blob_digest "$inner" | cut -d/ -f1)/0")
upload test/one "$one" "$short"
refused "a directory's wrong size" "a digest" "$(directory "$(text external)" "$(blob_digest "$short")")" "$true"
for bad in ../escaped /data/worker/escaped a/../../escaped; do
  refused "an output path" "a path" '' "$true$(bytes_field 7 "$(text "$bad/f")")"
  refused "an output file" "a path" '' "$true$(bytes_field 3 "$(text "$bad/f")")"
  refused "an output directory" "a path" '' "$true$(bytes_field 4 "$(text "$bad")")"
  refused "a working directory" "a path" '' "$true$(bytes_field 6 "$(text "$bad")")"
done
# variable NAME VALUE, both in hex
variable() { bytes_field 2 "$(bytes_field 1 "$1")$(bytes_field 2 "$2")"; }
refused "a variable's name with a =" "an environment variable" '' "$true$(variable "$(text A=B)" "$(text c)")"
refused "a variable's name with a NUL" "an environment variable" '' "$true$(variable "$(text A)00" "$(text c)")"
refused "a variable without a name" "duplicate entry" '' "$true$(variable '' "$(text c)")" # as the server sees it
refused "a variable's value with a NUL" "an environment variable" '' "$true$(variable "$(text A)" "$(text c)00")"
run '' "$true$(bytes_field 5 "$(property env-vars '{"A=B":"c"}')")"
# This is found when it would start, so the reason is its error output.
reason=$(blob_digest "$(text 'Invalid environment variable name: "A=B"')")
grep -aq "${reason%/*}" "$tmp/answer" || fail "a property's variable was not refused"
refused "an output inside another" "ancestor to another output" '' "$true$(bytes_field 3 "$(text a/b/f)")$(bytes_field 4 "$(text a)")"
# Only the worker sees these.
refused "a test's directory" "an output directory" '' "$true$(variable "$(text TEST_TMPDIR)" "$(text ../escaped)")"
for name_of in TEST_TMPDIR TEST_PREMATURE_EXIT_FILE; do
  refused "a malformed $name_of" "double separator" '' "$true$(variable "$(text $name_of)" "$(text a//b)")"
done
refused "an output below a link" "an output directory" "$(symlink "$(text d)" "$(text ..)")" "$true$(bytes_field 7 "$(text d/escaped/f)")"
[[ -z $(docker exec "$name" find /data -name '*escaped*') ]] || fail "a refused action left something"
echo "ok: refused names"

# Variables of a test that are as Bazel sends them, or odd but work. They must be sorted.
variables=$(variable "$(text TEST_PREMATURE_EXIT_FILE)" "$(text /a/b)")$(variable "$(text TEST_TMPDIR)" "$(text /tmp//x)")
variables+=$(variable "$(text TEST_WARNINGS_OUTPUT_FILE)" "$(text b/c/f)")
# shellcheck disable=SC2016 # the action's shell expands it
run '' "$(shell 'test -d b/c && echo "$TEST_TMPDIR" "$TEST_PREMATURE_EXIT_FILE" > out')$variables$(bytes_field 7 "$(text out)")"
odd=$(blob_digest "$(text '/tmp//x /a/b')0a")
grep -aq "${odd%/*}" "$tmp/answer" || fail "an action with odd variables: $(tr -cd '[:print:]' < "$tmp/answer" | cut -c1-500)"

# Ordinary names work, and an action can't change its inputs, which are links to the cache's files.
# shellcheck disable=SC2016 # the action's shell expands it
script='set -e
not() { if "$@" 2> /dev/null; then echo "it could: $*" >&2; exit 1; fi; }
for f in "a b/ü ..x" external/repo/f; do
  [ "$(cat "$f")" = content ]
  not cp /etc/hostname "$f"
  not chmod u+w "$f"
done
if ln "a b/ü ..x" hard 2> /dev/null; then not chmod 777 hard; fi
not touch external/repo/new
not touch /data/worker/cache/new
ln -s "$(readlink external/repo)/f" link
mv "a b/ü ..x" moved
echo unchanged > out'
tricky=$(file "$(text 'ü ..x')" "$blob")
upload test/one "$one" "$tricky"
upload test/one "$one" "$repository"
run "$(directory "$(text 'a b')" "$(blob_digest "$tricky")")$(directory "$(text external)" "$(blob_digest "$repository")")" \
  "$(shell "$script")$(for out in hard link moved out; do bytes_field 7 "$(text "$out")"; done)"
unchanged=$(blob_digest "$(text unchanged)0a")
grep -aq "${unchanged%/*}" "$tmp/answer" || fail "an action with ordinary names: $(tr -cd '[:print:]' < "$tmp/answer" | cut -c1-500)"

# intact: each file of the cache is what its name says, can't be written, and nothing else is there.
intact() {
  # shellcheck disable=SC2016 # the container's shell expands it
  docker exec "$name" bash -c '
    cd /data/worker/cache
    find . -name "*_dir" -prune -o -type f ! -name lru.txt -exec sha256sum {} + |
      awk "{ name = \$2; sub(/.*\//, \"\", name); sub(/_exec\$/, \"\", name); if (name != \$1) print \"not what it says: \" \$2 }"
    find . -type f ! -name lru.txt \( -perm /222 -o ! -user buildfarm \)
    find . -mindepth 1 -name "*_dir" -prune -o ! -type f ! -type d -print' > "$tmp/log"
  [[ ! -s $tmp/log ]] || fail "$1: the cache isn't intact"
}
intact "after the actions"
# A file that the worker never stored: the next start doesn't believe its name.
planted=$(blob_digest "$(text 'never stored')")
read_blob() { expect "$1" "a read $2" test/two "$two" google.bytestream.ByteStream/Read "$(bytes_field 1 "$(text "blobs/$3")")"; }
# shellcheck disable=SC2016 # the container's shell expands it
docker exec --user buildfarm "$name" bash -c 'file=$(find /data/worker/cache -name "$1")
  echo something else > "${file%/*}/$2"' - "${blob%/*}" "${planted%/*}"
docker stop --time 120 "$name" > /dev/null
grep -q 'stopped, cache kept' <<< "$(docker logs "$name" 2>&1)" || fail "the cache wasn't kept"
docker start "$name" > /dev/null
wait_ready 2
intact "after a restart"
read_blob 0 "of a file from before the restart" "$blob"
read_blob 5 "of a file that was never stored" "${planted%/*}/15"
lookup 0 "after the restart" test/one "$one" "$d"
echo "ok: the cache is intact, and stays after a restart"

# A worker that can't write its list must not leave an old one that the next start believes.
docker exec --user buildfarm "$name" mkdir -p /data/worker/cache/lru.txt/in-the-way ||
  fail "the list is still there while the worker runs"
docker stop --time 120 "$name" > /dev/null
grep -q 'could not be saved' <<< "$(docker logs "$name" 2>&1)" || fail "it doesn't say that the list is missing"
docker start "$name" > /dev/null
wait_ready 3
read_blob 5 "of a file from a cache without a list" "$blob"
echo "ok: without the worker's list the next start is empty"
echo "PASSED"
