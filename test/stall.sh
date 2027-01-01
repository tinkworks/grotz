#!/bin/bash
# Stops Buildfarm's worker for a while, with calls open, and checks that the records say so. Needs Docker,
# GROTZ_KEY and a container that runs the image.
#
#   GROTZ_KEY=... test/stall.sh CONTAINER grpc://localhost:8080
set -euo pipefail

container=$1
base="http://${2#grpc://}"
answers=$(mktemp -d)
worker=
calls=()
cleanup() {
  if [[ -n $worker ]]; then docker exec "$container" kill -CONT "$worker" || true; fi
  if [[ ${#calls[@]} -gt 0 ]]; then kill "${calls[@]}" 2> /dev/null || true; fi
  rm -rf "$answers"
}
trap cleanup EXIT
fail() {
  echo "FAILED: $*" >&2
  exit 1
}
get() { curl -fsS --max-time 30 -H "x-grotz-key: $GROTZ_KEY" "$base/$1"; }
# until_true SECONDS WHAT COMMAND...
until_true() {
  local limit=$((SECONDS + $1)) what=$2
  shift 2
  until "$@"; do
    if [[ $SECONDS -ge $limit ]]; then fail "$what"; fi
    sleep 1
  done
}
recorded() { grep -q "\"event\":\"$1\"" <<< "$(get records)"; }
threads() { [[ $(grep -c '^Full thread dump' <<< "$(get records/threads)") -ge $1 ]]; }

if [[ $(curl -sS -o /dev/null -w '%{http_code}' "$base/records") == 200 ]]; then fail "the records need no key"; fi

# A read of a file that isn't there: the server asks the worker, which doesn't answer while it is stopped.
# The message is a ReadRequest with only resource_name (field 1).
name="blobs/$(printf 'grotz-stall' | sha256sum | cut -d' ' -f1)/123456"
{
  printf '\0\0\0\0'
  printf '%b' "\\x$(printf '%02x' $((${#name} + 2)))\\x0a\\x$(printf '%02x' ${#name})"
  printf '%s' "$name"
} > "$answers/request"
# Nothing that watches may end the machine: kill the watcher's sleep once.
until_true 10 "start.sh doesn't watch" docker exec "$container" pkill -x -U root sleep
worker=$(docker exec "$container" pgrep -U buildfarm -f shard-worker_deploy.jar)
docker exec "$container" kill -STOP "$worker"
for i in 1 2 3; do
  curl -sS --http2-prior-knowledge --max-time 120 -H "x-grotz-key: $GROTZ_KEY" -H 'content-type: application/grpc' \
    -H 'te: trailers' -H 'x-grotz-client: tinkworks/grotz/stall-test' --data-binary "@$answers/request" \
    -o "$answers/$i" "$base/google.bytestream.ByteStream/Read" &
  calls+=($!)
done

until_true 60 "no stall was recorded" recorded stall
stall=$(get records | grep '"event":"stall"' | tail -1)
# The three begin some milliseconds apart, and the record is made once two have been quiet for long enough.
grep -q '"open":3,"quiet":[23],"waits_for":{"buildfarm to answer":[23]}' <<< "$stall" || fail "wrong record: $stall"
grep -q '"client":"tinkworks/grotz/stall-test"' <<< "$stall" || fail "the record doesn't name the client: $stall"
grep -q '^grotz_stalls_total 1$' <<< "$(get metrics/proxy)" || fail "the stall isn't counted"
# The server's threads at once. The worker can't answer before it goes on.
until_true 30 "no threads were written down" threads 1
docker exec "$container" kill -CONT "$worker"
worker=
until_true 60 "the end of the stall wasn't recorded" recorded over
[[ $(docker inspect --format '{{.State.Running}} {{.RestartCount}}' "$container") == "true 0" ]] || fail "the machine ended"
for directory in /data/records /data/dumps; do
  if docker exec "$container" setpriv --reuid buildfarm --regid buildfarm --clear-groups ls "$directory" > /dev/null 2>&1; then
    fail "Buildfarm can read $directory, and so could an action"
  fi
done
echo "stall recorded"
