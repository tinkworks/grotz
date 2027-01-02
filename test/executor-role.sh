#!/bin/bash
# The executor role: a main machine (ROLE unset: Valkey, server, CAS worker, proxy) and an executor
# machine (ROLE=executor: an execution-only worker using the main machine's server, Valkey and CAS
# over the proxy's private link). Actions run on the executor and their outputs must land in the
# main worker's cache before the result is reported. Needs Docker and bazelisk (as `bazel`).
#
#   test/executor-role.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
net=grotz-role-net
subnet=172.28.0.0/16
main=grotz-role-main
executor=grotz-role-executor
small=grotz-role-small
# The executor's /data is a volume, as on Fly, so that its cache can outlive a stop.
volume=grotz-role-executor-data
old=grotz-role-old-data
# A second pair, for the case that only waits (idle_stops).
idle_main=grotz-role-idle-main
idle=grotz-role-idle
idle_volume=grotz-role-idle-data
idle_case=
# Executors that start without a main machine, or whose worker never comes so far, or is slow (#140).
alone=grotz-role-alone
hung=grotz-role-hung
slow=grotz-role-slow
port=8091
work=$(mktemp -d)
project=$(cd "$(dirname "$0")/project" && pwd)
key=$(openssl rand -hex 32)

cleanup() {
  if [[ -n $idle_case ]]; then
    kill "$idle_case" 2> /dev/null || true
    wait "$idle_case" 2> /dev/null || true
  fi
  for c in "$small" "$executor" "$main" "$idle" "$idle_main" "$alone" "$hung" "$slow"; do docker rm --force "$c" > /dev/null 2>&1 || true; done
  docker network rm "$net" > /dev/null 2>&1 || true
  docker volume rm "$volume" "$old" "$idle_volume" > /dev/null 2>&1 || true
  for base in "$work"/base*; do
    if [[ -d $base ]]; then (cd "$project" && bazel --output_base="$base" shutdown) > /dev/null 2>&1 || true; fi
  done
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
trap 'echo "FAILED: line $LINENO: $BASH_COMMAND" >&2' ERR

# log CONTAINER TEXT: waits until TEXT is in the container's log.
log() {
  local text
  for _ in {1..240}; do
    text=$(docker logs "$1" 2>&1)
    if grep -q "$2" <<< "$text"; then return 0; fi
    sleep 0.5
  done
  tail -30 <<< "$text" >&2
  fail "$1: '$2' never appeared"
}
fail() {
  echo "FAILED: $*" >&2
  exit 1
}

docker network create --subnet "$subnet" "$net" > /dev/null 2> /dev/null || true
# The main machine. The private link listens on every address of this test network, and allows it.
docker run --detach --name "$main" --privileged --network "$net" --tmpfs /data:size=2g \
  --env "GROTZ_KEY=$key" \
  --env PRIVATE_PORTS=8980,8981,6379 --env PRIVATE_ALLOW="$subnet" --env PRIVATE_BIND=0.0.0.0 \
  --publish "127.0.0.1:$port:8080" --stop-timeout 120 "$image" > /dev/null
log "$main" '^start: ready'
image_id=$(docker exec "$main" sha256sum /etc/image-id | cut -d' ' -f1)

# Only the main machine's `proxy serve` holds the private link's open ports, not Valkey, the JVMs and the rest
# (start.sh, which is process 1, keeps them for it).
holders=$(docker exec "$main" bash -c '
  ports=$(tr "\0" "\n" < /proc/1/environ | sed -n "s/^PRIVATE_FDS=//p")
  for port in ${ports//,/ }; do
    socket=$(readlink "/proc/1/fd/${port#*=}")
    for p in /proc/[0-9]*; do
      if [[ $p != /proc/1 && $(readlink "$p"/fd/* 2> /dev/null) == *"$socket"* ]]; then
        echo "${port%=*} $(tr "\0" " " < "$p/cmdline" | cut -c1-60)"
      fi
    done
  done')
[[ $(sort <<< "$holders") == $'6379 proxy serve \n8980 proxy serve \n8981 proxy serve ' ]] ||
  fail "these hold the private link's ports: $holders"

# Without a main machine the worker ends by itself after about 40 s, and the executor with it. A worker that hangs
# before it has reached the main machine is ended after 100 s, but not one that has, and still lists its cache: its
# own port is open, its metrics' isn't. These wait beside the other cases, and the last two have only a stand-in
# for the worker.
start_alone() {
  local name=$1 worker=$2
  docker create --name "$name" --privileged --network "$net" --tmpfs /data:size=1g \
    --env ROLE=executor --env MAIN_HOST=grotz-role-nobody --env EXECUTOR_NAME="$name" --env "GROTZ_KEY=$key" \
    --env MAIN_IMAGE_ID="$image_id" --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 "$image" > /dev/null
  if [[ -n $worker ]]; then
    printf '#!/bin/sh\nexec %s\n' "$worker" > "$work/java"
    chmod 755 "$work/java"
    docker cp --quiet "$work/java" "$name:/usr/local/bin/java"
  fi
  docker start "$name" > /dev/null
}
start_alone "$alone" ''
start_alone "$slow" 'proxy forward 127.0.0.1:8982 127.0.0.1:1'
start_alone "$hung" 'sleep infinity'

# With nothing to do, an executor stops itself in order, so that its machine stops. That takes a minute, the
# least that the proxy allows (proxy/idle.go), so it runs beside the other cases, with a main machine of its own.
# Both have another image id than the image, as after a deploy, so the minute also shows that such a pair stays
# together.
idle_stops() {
  docker exec "$main" cat /etc/image-id > "$work/idle-image-id"
  echo another >> "$work/idle-image-id"
  docker create --name "$idle_main" --privileged --network "$net" --tmpfs /data:size=1g \
    --env "GROTZ_KEY=$key" \
    --env PRIVATE_PORTS=8980,8981,6379 --env PRIVATE_ALLOW="$subnet" --env PRIVATE_BIND=0.0.0.0 \
    --stop-timeout 120 "$image" > /dev/null
  docker cp --quiet "$work/idle-image-id" "$idle_main:/etc/image-id"
  docker start "$idle_main" > /dev/null
  log "$idle_main" '^start: ready'
  docker volume rm "$idle_volume" > /dev/null 2>&1 || true
  docker create --name "$idle" --privileged --network "$net" --mount "type=volume,src=$idle_volume,dst=/data" \
    --env ROLE=executor --env MAIN_HOST="$idle_main" --env EXECUTOR_NAME="$idle" --env "GROTZ_KEY=$key" \
    --env MAIN_IMAGE_ID="$(docker exec "$idle_main" sha256sum /etc/image-id | cut -d' ' -f1)" --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 \
    --env EXECUTOR_IDLE_MINUTES=1 "$image" > /dev/null
  docker cp --quiet "$work/idle-image-id" "$idle:/etc/image-id"
  docker start "$idle" > /dev/null
  local known='' text
  for _ in {1..120}; do
    known=$(docker exec "$idle_main" valkey-cli -h 127.0.0.1 hget Workers_execute "$idle:8982" || true)
    if [[ -n $known ]]; then break; fi
    sleep 0.5
  done
  [[ -n $known ]] || fail "the executor that is to be idle did not register"
  [[ $(timeout 240 docker wait "$idle") == 0 ]] ||
    { docker logs "$idle" 2>&1 | tail -20 >&2; fail "the idle executor did not stop by itself with 0"; }
  text=$(docker logs "$idle" 2>&1)
  if ! grep -q 'idle for 1m0s' <<< "$text" || ! grep -q 'stopped, cache kept' <<< "$text"; then
    tail -20 <<< "$text" >&2
    fail "the idle executor did not stop in order"
  fi
}
idle_stops > "$work/idle.log" 2>&1 &
idle_case=$!

# The executor: no cache of its own that matters, and it reaches the main machine by name.
docker volume rm "$volume" > /dev/null 2>&1 || true
docker run --detach --name "$executor" --privileged --network "$net" --mount "type=volume,src=$volume,dst=/data" \
  --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME="$executor" --env "GROTZ_KEY=$key" \
  --env MAIN_IMAGE_ID="$image_id" --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 \
  "$image" > /dev/null
log "$executor" 'initialized'
for _ in {1..120}; do
  if [[ -n $(docker exec "$main" valkey-cli -h 127.0.0.1 hget Workers_execute "$executor:8982") ]]; then break; fi
  sleep 0.5
done
[[ -n $(docker exec "$main" valkey-cli -h 127.0.0.1 hget Workers_execute "$executor:8982") ]] ||
  fail "the executor did not register"
# Its warnings and errors go to its volume, as the main machine's do (test/evicted.sh reads those).
docker exec "$executor" test -f /data/jvm/worker-errors.0.log || fail "the executor keeps no log of errors"
# An old image must refuse to run.
if docker run --rm --network "$net" --env ROLE=executor --env MAIN_HOST="$main" \
  --env EXECUTOR_NAME=x --env MAIN_IMAGE_ID=not-this-image "$image" 2> "$work/old.log"; then
  fail "an executor with another image id did not refuse"
fi
grep -q 'refusing' "$work/old.log" || { cat "$work/old.log" >&2; fail "an executor with another image id did not refuse"; }
# So must one whose disk can't hold the default 10 GB cache and room for actions.
if timeout 120 docker run --rm --name "$small" --network "$net" --tmpfs /data:size=1g --env ROLE=executor \
  --env MAIN_HOST="$main" --env EXECUTOR_NAME=y --env MAIN_IMAGE_ID="$image_id" --env "GROTZ_KEY=$key" \
  "$image" 2> "$work/small.log"; then
  fail "an executor with too little disk did not refuse"
fi
grep -q 'need more' "$work/small.log" || { cat "$work/small.log" >&2; fail "an executor with too little disk did not refuse"; }

# A volume that was a main machine's: refused, and untouched, unless it is said to be one; then what that
# left is deleted, even with this image's marker. (It stops after that, for want of room.)
docker volume rm "$old" > /dev/null 2>&1 || true
on_old() { timeout 120 docker run --rm --name "$small" --network "$net" --mount "type=volume,src=$old,dst=/data" "$@"; }
on_old --entrypoint sh "$image" -c 'cd /data && mkdir redis worker records dumps jvm && touch worker/old && cp /etc/image-id clean'
adopt() {
  on_old --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME=z --env MAIN_IMAGE_ID="$image_id" \
    --env "GROTZ_KEY=$key" --env CACHE_BYTES=1000000000000000 "$@" "$image" > "$work/old.log" 2>&1
}
if adopt; then fail "an executor ran on a main machine's volume"; fi
grep -q 'refusing to run without DROP_MAIN_DATA' "$work/old.log" || { cat "$work/old.log" >&2; fail "an executor did not refuse a main machine's volume"; }
on_old --entrypoint test "$image" -e /data/worker/old || fail "a refused start touched the volume"
if adopt --env DROP_MAIN_DATA=yes; then fail "an executor with too little disk did not refuse"; fi
grep -q 'need more' "$work/old.log" || { cat "$work/old.log" >&2; fail "an adopted volume stopped the start early"; }
[[ $(on_old --entrypoint sh "$image" -c 'cd /data && ls -d redis records dumps clean worker/old 2> /dev/null' || true) == "" ]] ||
  fail "a main machine's data is left on an adopted volume"

# remote BASE COMMAND ARGS...: Bazel in test/project against the main machine.
remote() {
  local base=$1 cmd=$2
  shift 2
  (cd "$project" && bazel --output_base="$work/$base" "$cmd" --config="$arch" \
    --remote_executor="grpc://localhost:$port" --remote_header="x-grotz-key=$key" "$@")
}

# executed: how many actions the executor has finished, from its worker metrics. 0 while it has none.
executed() {
  docker exec "$executor" bash -c 'exec 3<> /dev/tcp/127.0.0.1/9090
    printf "GET /metrics HTTP/1.0\r\n\r\n" >&3; cat <&3' 2> /dev/null |
    awk '/^execution_time_ms_count/ { n += $2 } END { print n + 0 }' || true
}

# The main worker executes too, so a build may run nothing on the executor. Build new actions
# (a salt changes their keys) until the executor has run some: those are the ones whose outputs
# must be written through.
remote base1 test //:greeting_test --action_env=GROTZ_SALT=0 > "$work/t1.log" 2>&1 || { cat "$work/t1.log" >&2; fail "the first build failed"; }
grep -q 'PASSED' "$work/t1.log" || fail "the first build did not run the test"
salt=0
while [[ $(executed) -eq 0 && $salt -lt 10 ]]; do
  salt=$((salt + 1))
  remote base1 test //:greeting_test --action_env=GROTZ_SALT=$salt > "$work/t1.log" 2>&1 ||
    { cat "$work/t1.log" >&2; fail "build $salt failed"; }
done
[[ $(executed) -gt 0 ]] || fail "no action ran on the executor in 11 builds"
# The executor finds the main worker by the name it registered in Valkey (127.0.0.1:8981); that
# must reach the main machine from the executor too (start-executor.sh), or writes go nowhere.
# (Read the log whole first: grep -q would end the pipe early, and pipefail call that no match.)
executor_log=$(docker logs "$executor" 2>&1)
if grep -q 'error uploading outputs' <<< "$executor_log"; then
  grep -A12 'error uploading outputs' <<< "$executor_log" | tail -20 >&2
  fail "the executor could not write its outputs to the main worker"
fi
# Outputs were written through to the main worker: it has cache files for them.
[[ -n $(docker exec "$main" find /data/worker/cache -type f -print -quit) ]] || fail "the main cache is empty"
# The executor has them in its read-through cache.
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] || fail "the executor cache is empty"

# Stop the executor: a new output base still gets the results from the main machine.
docker stop --time 120 "$executor" > /dev/null
grep -q 'stopped, cache kept' <<< "$(docker logs "$executor" 2>&1)" ||
  { docker logs "$executor" 2>&1 | tail -20 >&2; fail "the executor's orderly stop did not mark its cache whole"; }
remote base2 test //:greeting_test --action_env=GROTZ_SALT=$salt > "$work/t2.log" 2>&1 || { cat "$work/t2.log" >&2; fail "the build without the executor failed"; }
grep -q 'remote cache hit' "$work/t2.log" || fail "the second build did not hit the remote cache"

# Start it again: it keeps the cache of its orderly stop.
docker start "$executor" > /dev/null
log "$executor" 'kept the cache of the last orderly stop'
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] || fail "the executor's kept cache is empty"

# It answers a wake request with the key, and only with it (proxy awake, which Fly's proxy starts
# the machine for).
wake_status() {
  docker exec "$executor" bash -c 'exec 3<> /dev/tcp/127.0.0.1/8080
    printf "POST /wake HTTP/1.0\r\nx-grotz-key: %s\r\nx-grotz-image: %s\r\n\r\n" "$1" "$2" >&3; head -1 <&3' \
    _ "$1" "${2:-$image_id/link1}" | tr -d '\r' # proxy/private.go, linkID
}
[[ $(wake_status "$key") == *' 204 '* ]] || fail "the executor refused a wake with the key: $(wake_status "$key")"
[[ $(wake_status "$(printf '%064d' 0)") == *' 401 '* ]] || fail "the executor took a wake with a wrong key"
# It ends when a main machine with another image wakes it: that one was deployed without it.
[[ $(wake_status "$key" another-image) == *' 409 '* ]] || fail "the executor took a wake from another image"
[[ $(timeout 60 docker wait "$executor") == 0 ]] || fail "the executor did not stop in order for a main machine with another image"
starts=$(($(docker logs "$executor" 2>&1 | grep -c 'initialized') + 1))
docker start "$executor" > /dev/null

# The main machine restarts, as in a deploy, while the executor asks it for work. The executor waits: it
# used to ask thousands of times a minute. Then it takes work again.
# Buildfarm says the first when the name is unknown, and the second when the connection is refused.
errors() {
  docker exec "$executor" sh -c 'cat /data/jvm/worker-errors.*.log' |
    grep -cE '^SEVERE: .*stage terminated|was unavailable for match' || true
}
# It must be at work first: its last start is only just under way.
for _ in {1..240}; do
  if [[ $(docker logs "$executor" 2>&1 | grep -c 'initialized') -ge "$starts" ]]; then break; fi
  sleep 0.5
done
[[ $(docker logs "$executor" 2>&1 | grep -c 'initialized') -ge "$starts" ]] || fail "the executor did not come back"
before_errors=$(errors)
docker stop --time 120 "$main" > /dev/null
sleep 45 # as long as a deploy, and longer than the 30 s for which Java remembers an address
docker start "$main" > /dev/null
for _ in {1..240}; do
  if [[ $(docker logs "$main" 2>&1 | grep -c '^start: ready') -ge 2 ]]; then break; fi
  sleep 0.5
done
[[ $(docker logs "$main" 2>&1 | grep -c '^start: ready') -ge 2 ]] || fail "the main machine did not come back"
more=$(($(errors) - before_errors))
((more < 50)) || fail "the executor failed to take work $more times while the main machine restarted"
before=$(executed)
last=$((salt + 40))
while [[ $(executed) -le $before && $salt -lt $last ]]; do
  salt=$((salt + 1))
  remote base2 test //:greeting_test --action_env=GROTZ_SALT=$salt > "$work/t3.log" 2>&1 ||
    { cat "$work/t3.log" >&2; fail "a build after the main machine's restart failed"; }
done
[[ $(executed) -gt $before ]] || fail "the executor took no work after the main machine's restart"

# The main machine is replaced by one with another image, in place, while the executor is awake and asks it
# for work (#136). The executor must get none, and stop in order. The main machine forgets on a stop who was
# registered, so a registration would show that the executor reached the new Valkey.
registered() { docker exec "$main" valkey-cli -h 127.0.0.1 hget Workers_execute "$executor:8982"; }
[[ -n $(registered) ]] || fail "the executor was not registered before the main machine was replaced"
docker exec "$main" sh -c 'echo another >> /etc/image-id'
docker cp --quiet "$main:/etc/image-id" "$work/image-id"
docker restart --time 120 "$main" > /dev/null
for _ in {1..240}; do
  if [[ $(docker logs "$main" 2>&1 | grep -c '^start: ready') -ge 3 ]]; then break; fi
  sleep 0.5
done
remote base2 test //:greeting_test --action_env=GROTZ_SALT=another > "$work/t4.log" 2>&1 ||
  { cat "$work/t4.log" >&2; fail "a build on the main machine with another image failed"; }
[[ $(timeout 120 docker wait "$executor") == 0 ]] ||
  { docker logs "$executor" 2>&1 | tail -20 >&2; fail "the executor did not stop in order for a main machine that was replaced"; }
grep -q 'forward: the main machine has another image' <<< "$(docker logs "$executor" 2>&1)" ||
  fail "the executor stopped, but not for the main machine's image"
[[ -z $(registered) ]] || fail "an executor on another image reached the main machine's Valkey"

# Deployed on that image too, it works for that machine.
docker rm --force "$executor" > /dev/null
docker create --name "$executor" --privileged --network "$net" --mount "type=volume,src=$volume,dst=/data" \
  --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME="$executor" --env "GROTZ_KEY=$key" \
  --env MAIN_IMAGE_ID="$(docker exec "$main" sha256sum /etc/image-id | cut -d' ' -f1)" \
  --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 "$image" > /dev/null
docker cp --quiet "$work/image-id" "$executor:/etc/image-id"
docker start "$executor" > /dev/null
for _ in {1..120}; do
  if [[ -n $(registered) ]]; then break; fi
  sleep 0.5
done
[[ -n $(registered) ]] || fail "the executor with the new image did not register"

if ! wait "$idle_case"; then
  idle_case=
  cat "$work/idle.log" >&2
  fail "the case of the idle executor failed"
fi
idle_case=
# The executors without a main machine (start_alone) have had their time.
[[ $(timeout 60 docker wait "$alone") == 1 ]] ||
  { docker logs "$alone" 2>&1 | tail -20 >&2; fail "an executor without a main machine did not end"; }
[[ $(timeout 110 docker wait "$hung") == 0 ]] || fail "an executor whose worker hangs at its start stays on"
grep -q "didn't connect to the main machine in 100 s" <<< "$(docker logs "$hung" 2>&1)" ||
  { docker logs "$hung" 2>&1 | tail -20 >&2; fail "the executor whose worker hangs ended for another reason"; }
sleep 2 # it began before the one that hung, so it has had longer than that one
[[ $(docker inspect --format '{{.State.Running}}' "$slow") == true ]] ||
  { docker logs "$slow" 2>&1 | tail -20 >&2; fail "an executor whose worker is slow to list its cache was ended"; }
# The executor that was deployed on the replaced main machine's image is still at work.
[[ $(docker inspect --format '{{.State.Running}}' "$executor") == true ]] ||
  { docker logs "$executor" 2>&1 | tail -20 >&2; fail "the executor with the new image did not stay"; }

echo "ok: executor registered, old image and small disk refused, actions ran and wrote through, results kept without the executor, its cache kept across an orderly stop, woken with the key only, stopped for another image that woke it or that it connected to, refused a main machine's volume, waited for the main machine while it restarted ($more errors), stopped itself when idle and when it started without a main machine"
