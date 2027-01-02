#!/bin/bash
# The second tier of the cache, in a bucket: a build fills it with files (#67) and results (#94), and after the
# machine and its volume are lost the next build is all hits. No result gets to another image or tenant. A bucket that hangs, loses a blob or gives wrong bytes, and the death
# of each process of the tier, cost time and no build. Needs Docker and bazelisk (as `bazel`).
#
#   test/r2.sh IMAGE [amd64|arm64] [all|works|breaks|lies]
#
# CI runs `works` and `breaks` at the same time. `lies` is the end of `breaks`, alone.
#
# The bucket is a Versity S3 Gateway (Apache-2.0) over a directory, which checks signatures and hashes. grotz
# gets to it through a forwarder that can send as slowly as it is told.
set -euo pipefail

image=$1
arch=${2:-amd64}
part=${3:-all}
[[ $part =~ ^(all|works|breaks|lies)$ ]] || { echo "no part $part" >&2; exit 2; }
name=grotz-r2
bucket=grotz-r2-bucket # the container, its network and its volume
wire=grotz-r2-wire
liar=grotz-r2-liar
gateway=versity/versitygw:v1.0.20@sha256:c2f9b9289d237b85736214dfbef376b7d092b8540e1456d547aaa35dd03ad0b3
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
R2_ACCESS_KEY_ID=test$(openssl rand -hex 8)
R2_SECRET_ACCESS_KEY=$(openssl rand -hex 32)
GROTZ_ROOT=$(openssl rand -hex 32)
export GROTZ_KEY GROTZ_ROOT R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY
export R2_ENDPOINT=http://$wire:7070 R2_BUCKET=blobs
tmp=$(mktemp -d)
log=$tmp/log
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$tmp/rc"
remove_grotz() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  docker volume rm --force "$name" > /dev/null 2>&1 || true
}
cleanup() {
  bazel --output_base="$tmp/gates" shutdown > /dev/null 2>&1 || true
  chmod -R u+w "$tmp" 2> /dev/null || true
  remove_grotz
  docker rm --force "$bucket" "$wire" "$liar" > /dev/null 2>&1 || true
  docker volume rm --force "$bucket" > /dev/null 2>&1 || true
  docker network rm "$bucket" > /dev/null 2>&1 || true
  rm -rf "$tmp" r2
}
trap cleanup EXIT
fail() {
  tail -40 "$log" >&2 || true
  docker logs "$name" 2>&1 | grep -E 'WARNING|SEVERE|start: |store: |delegate: ' | cut -c1-300 | tail -40 >&2 || true
  metrics | grep -vE '^#|_bucket' >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
# logged MESSAGE: how often it is in the log.
logged() { docker logs "$name" 2>&1 | grep -c "$1" || true; }
# start ARGS...: with an empty volume, and waits until it is ready.
start() {
  remove_grotz
  docker run --detach --name "$name" --privileged --env GROTZ_KEY --volume "$name:/data" \
    --publish 127.0.0.1:8083:8080 --stop-timeout 120 "$@" "$image" > /dev/null
  for _ in {1..240}; do
    if [[ $(logged '^start: ready') -gt 0 ]]; then return; fi
    sleep 0.5
  done
  fail "not ready"
}
with_bucket=(--network "$bucket" --env R2_ENDPOINT --env R2_BUCKET --env R2_ACCESS_KEY_ID --env R2_SECRET_ACCESS_KEY)
remote() {
  bazel --bazelrc="$tmp/rc" "$1" --config="$arch" --remote_executor=grpc://localhost:8083 "${@:2}" > "$log" 2>&1
}
metrics() { curl -fsS --max-time 10 -H "x-grotz-key: $GROTZ_KEY" http://localhost:8083/metrics/store; }
# metric NAME: its value, a name with its labels.
metric() { metrics | awk -v name="$1" '$1 == name { print $2 }'; }
# restored: how many results came back from the bucket, as the proxy counts them.
restored() {
  curl -fsS --max-time 10 -H "x-grotz-key: $GROTZ_KEY" http://localhost:8083/metrics/proxy |
    awk '$1 == "grotz_results_restored_total" { print $2 }'
}
# ran: how many actions of the last build ran, by Bazel's own count ("12 processes: 3 remote cache hit, 9 remote.").
ran() { sed -n 's/^INFO: .* process.*[ :]\([0-9][0-9]*\) remote[,.].*/\1/p' "$log" | tail -1 | grep . || echo 0; }
# copied: everything is in the bucket, the results too.
copied() {
  for _ in {1..240}; do
    if [[ $(metric grotz_store_upload_queue) == 0 && $(metric grotz_store_breaker_open) == 0 &&
      $(metric grotz_store_results_waiting) == 0 ]]; then return; fi
    sleep 0.5
  done
  fail "$1: the files were not copied"
}
# in_bucket COMMAND: sh, where the bucket's directory is /bucket.
in_bucket() { docker run --rm --volume "$bucket:/bucket" --entrypoint sh "$image" -c "$1"; }
# files N...: a package of new files, and for each an action that reads it, and takes 2 s.
files() {
  rm -rf r2
  mkdir r2
  local n
  for n in "$@"; do
    head -c $((n * 1000000)) /dev/urandom > "r2/in$n"
    echo "genrule(name = \"use$n\", srcs = [\"in$n\"], outs = [\"out$n\"], cmd = \"sleep 2 && cat \$< \$< > \$@\", tags = [\"manual\"])"
  done > r2/BUILD.bazel
}
# rate N: what comes from the bucket takes its time, N bytes a second for each connection; 0: all at once.
rate() { docker exec "$wire" sh -c "echo $1 > /tmp/new && mv /tmp/new /tmp/rate"; }
# sent: how many bytes came from the bucket.
sent() { docker exec "$wire" cat /tmp/sent; }
# only_in_bucket FILE...: puts new files there, as if an earlier build had.
only_in_bucket() {
  local sum file
  rm -rf "$tmp/cas"
  mkdir "$tmp/cas"
  while read -r sum file; do
    cp "${file#\*}" "$tmp/cas/$sum-$(($(wc -c < "${file#\*}")))"
  done < <(openssl dgst -sha256 -r "$@")
  tar -C "$tmp/cas" -cf - . | docker run --rm --interactive --volume "$bucket:/bucket" --entrypoint sh "$image" \
    -c 'tar -C /bucket/blobs/cas --no-same-owner -xf - 2> /dev/null'
}
# many N: a package with one action that reads N files of 41 kB, which are only in the bucket.
many() {
  rm -rf r2
  mkdir -p r2/many
  head -c $(($1 * 41000)) /dev/urandom | split -b 41000 -a 4 - r2/many/
  only_in_bucket r2/many/*
  echo 'genrule(name = "many", srcs = glob(["many/*"]), outs = ["sum"], cmd = "cat r2/many/* | cksum > $@", tags = ["manual"])' \
    > r2/BUILD.bazel
}
sha() { openssl dgst -sha256 -r "$1" | cut -c1-64; }

docker network create "$bucket" > /dev/null
in_bucket 'mkdir -p /bucket/blobs'
# Its root user's key; it reads ROOT_ACCESS_KEY and ROOT_SECRET_KEY.
ROOT_ACCESS_KEY=$R2_ACCESS_KEY_ID ROOT_SECRET_KEY=$R2_SECRET_ACCESS_KEY docker run --detach --name "$bucket" \
  --network "$bucket" --volume "$bucket:/bucket" --env ROOT_ACCESS_KEY --env ROOT_SECRET_KEY \
  "$gateway" --region auto --quiet --keep-alive posix /bucket > /dev/null

docker run --detach --name "$wire" --network "$bucket" --env TO="$bucket" --entrypoint python3 "$image" -c '
import os, socket, threading, time
lock, sent = threading.Lock(), 0
def write(name, n):
    with open(name + ".new", "w") as f: f.write(str(n))
    os.rename(name + ".new", name)
def pump(a, b, down):
    global sent
    try:
        while True:
            rate = int(open("/tmp/rate").read()) if down else 0
            data = a.recv(min(65536, rate // 10) if rate else 65536)
            if not data: break
            if rate: time.sleep(len(data) / rate)
            b.sendall(data)
            if down:
                with lock:
                    sent += len(data)
                    write("/tmp/sent", sent)
    except OSError: pass
    for s in a, b:
        try: s.shutdown(socket.SHUT_RDWR)
        except OSError: pass
def serve(a):
    try: b = socket.create_connection((os.environ["TO"], 7070))
    except OSError: return a.close()
    threading.Thread(target=pump, args=(a, b, False), daemon=True).start()
    pump(b, a, True)
write("/tmp/rate", 0); write("/tmp/sent", 0)
listener = socket.create_server(("", 7070), backlog=1024)
while True: threading.Thread(target=serve, args=(listener.accept()[0],), daemon=True).start()
' > /dev/null

reads() { metric "grotz_store_reads_total{result=\"$1\"}"; }
# during WHAT FUNCTION: a build of new files, one of them, of 80 MB, only in the bucket, and FUNCTION while
# the store reads that one at up to 20 MB a second.
during() {
  files 1 2 3 4 5 6 7 8 80
  local start building status=0 before read='' sum
  sum=$(sha r2/in80)
  only_in_bucket r2/in80
  rate 20000000
  start=$SECONDS
  before=$(sent)
  remote build --jobs=4 //r2:use{80,1,2,3,4,5,6,7,8} &
  building=$!
  for _ in {1..100}; do
    if [[ $(($(sent) - before)) -gt 4000000 ]]; then
      read=yes
      break
    fi
    sleep 0.1
  done
  [[ -n $read ]] || fail "$1: nothing was read from the bucket"
  [[ -z $(docker exec "$name" find /data/worker/cache -name "$sum" -size 80000000c) ]] ||
    fail "$1: the file had arrived before"
  "$2"
  wait $building || status=$?
  [[ $status == 0 ]] || fail "$1: the build failed"
  [[ $((SECONDS - start)) -lt 60 ]] || fail "$1: the build took $((SECONDS - start)) s"
  [[ $(logged 'Removed worker') == 0 ]] || fail "$1: the server dropped the worker"
  echo "ok: $1, $((SECONDS - start)) s"
}

# text: one more file, and its action, of text that shrinks. The others don't.
text() {
  head -c 6000000 /dev/urandom | od -An -v -tx1 > r2/text
  # shellcheck disable=SC2016 # for make
  echo 'genrule(name = "usetext", srcs = ["text"], outs = ["outtext"], cmd = "cat $< $< > $@", tags = ["manual"])' >> r2/BUILD.bazel
}

# The tier does what it is for.
works() {
  start --env R2_BUCKET # one setting isn't all
  if docker exec "$name" pgrep -f 'proxy (store|delegate)' > /dev/null; then fail "without the settings: a process more"; fi
  if docker exec "$name" test -e /run/buildfarm.yml; then fail "without the settings: other settings for Buildfarm"; fi
  echo "ok: nothing of it without the settings"

  start "${with_bucket[@]}"
  # Only `proxy store` has the key, and only the delegate gets to its socket. `env -i`, because what docker
  # exec starts has the container's environment.
  # shellcheck disable=SC2016 # expanded in the container
  holders=$(docker exec "$name" env -i sh -c 'for p in /proc/[0-9]*; do
    if tr "\0" "\n" < $p/environ 2> /dev/null | grep -q "^R2_"; then stat -c %U $p; fi; done' | sort -u)
  [[ $holders == store ]] || fail "the bucket's settings are in the environment of: $holders"
  socket() { docker exec "$name" setpriv --reuid "$1" --regid "$1" --clear-groups curl -fsS --max-time 5 --unix-socket /run/grotz-store/socket http://store/metrics > /dev/null 2>&1; }
  socket delegate || fail "the delegate can't reach the store"
  for user in buildfarm action keycheck redis history; do
    if socket "$user"; then fail "$user can reach the store"; fi
  done
  # The other socket, for results: 404 from a store that answers, and 000 from none.
  results_socket() {
    docker exec "$name" setpriv --reuid "$1" --regid "$1" --clear-groups curl -s --max-time 5 -o /dev/null \
      -w '%{http_code}' --unix-socket /run/grotz-results/socket http://store/metrics || true
  }
  [[ $(results_socket keycheck) == 404 ]] || fail "the proxy can't reach the store's results"
  for user in buildfarm action delegate redis history; do
    [[ $(results_socket "$user") == 000 ]] || fail "$user can reach the store's results"
  done
  echo "ok: the key and the socket are kept apart"

  files 1 2 9
  text
  remote clean
  remote test //... || fail "the first build"
  remote build //r2:use1 //r2:use2 //r2:use9 //r2:usetext || fail "the first build of files"
  copied "the first build"
  [[ $(metric 'grotz_store_uploads_total{result="ok"}') -gt 20 ]] || fail "hardly anything was copied"
  [[ $(metric 'grotz_store_uploads_total{result="corrupt"}') == 0 ]] || fail "files that change while they are copied"
  # The list of results was empty, so a miss was known without a question to the bucket.
  [[ $(metric 'grotz_store_results_asked_total{answer="unlisted"}') -gt 10 && $(metric 'grotz_store_results_asked_total{answer="miss"}') -lt 5 ]] ||
    fail "the bucket was asked for results that it doesn't have"
  for n in 1 2 9; do
    in_bucket "test -s /bucket/blobs/cas/$(sha "r2/in$n")-$((n * 1000000))" || fail "in$n isn't in the bucket"
  done
  echo "ok: a build fills the bucket"
  text=$(sha r2/text)
  length=$(($(wc -c < r2/text)))
  packed=$(in_bucket "stat -c %s /bucket/blobs/cas/$text-$length")
  [[ $packed -lt $((length * 2 / 3)) ]] || fail "$length bytes of text take $packed in the bucket"
  [[ $(in_bucket "gzip -dc < /bucket/blobs/cas/$text-$length | sha256sum | cut -c1-64") == "$text" ]] || fail "the text isn't in its object"
  echo "ok: $length bytes of text take $packed in the bucket"

  docker kill "$name" > /dev/null
  start "${with_bucket[@]}"
  remote clean
  remote test //... || fail "a build after the loss of the volume"
  [[ $(ran) == 0 ]] || fail "after the loss of the volume $(ran) actions ran again"
  remote build //r2:use1 //r2:use2 //r2:use9 //r2:usetext || fail "a build of files after the loss of the volume"
  [[ $(ran) == 0 ]] || fail "after the loss of the volume $(ran) actions with files ran again"
  [[ $(restored) -gt 10 ]] || fail "only $(restored) results came from the bucket"
  echo "ok: after the loss of the volume the same build is all hits, $(restored) results from the bucket"

  # Another image, as far as its name for results goes.
  echo another > "$tmp/image-id"
  chmod 644 "$tmp/image-id"
  start "${with_bucket[@]}" --volume "$tmp/image-id:/etc/image-id:ro"
  remote clean
  remote build //r2:use1 || fail "a build with another image"
  [[ $(ran) == 1 && $(restored) == 0 ]] || fail "another image got a result: $(ran) actions ran"
  echo "ok: another image gets no result"

  docker kill "$name" > /dev/null
  # Before the next build asks, one blob is lost, and one has changed. Its actions run, or nothing would read them.
  in_bucket "rm /bucket/blobs/cas/$(sha r2/in1)-1000000 &&
    printf x | dd of=/bucket/blobs/cas/$(sha r2/in2)-2000000 bs=1 seek=1999999 conv=notrunc 2> /dev/null"
  start "${with_bucket[@]}"
  remote clean
  remote test --noremote_accept_cached //... || fail "a build after the loss of the volume, without results"
  before=$(metric grotz_store_read_bytes_total)
  remote build --noremote_accept_cached //r2:usetext || fail "a build of a packed file after the loss of the volume"
  [[ $(($(metric grotz_store_read_bytes_total) - before)) -ge $length ]] || fail "the packed file didn't come from the bucket"
  remote build --noremote_accept_cached //r2:use1 //r2:use2 //r2:use9 || fail "a build of files after the loss of the volume"
  [[ $(metric 'grotz_store_reads_total{result="hit"}') -gt 10 ]] || fail "hardly anything came from the bucket"
  [[ $(metric 'grotz_store_reads_total{result="corrupt"}') -ge 1 ]] || fail "the changed blob wasn't noticed"
  copied "after the loss of the volume"
  for n in 1 2; do
    [[ $(in_bucket "sha256sum < /bucket/blobs/cas/$(sha "r2/in$n")-$((n * 1000000)) | cut -c1-64") == $(sha "r2/in$n") ]] ||
      fail "in$n wasn't copied again"
  done
  echo "ok: the next build reads from it, and a lost and a changed blob are uploaded again"

  # Two tenants, each with its own platform (BUILD.bazel).
  tenant_key() { printf 'grotz-key/v1/test/%s' "$1" | openssl dgst -sha256 -hmac "$GROTZ_ROOT" | sed 's/.* //'; }
  # tenant NAME COMMAND...: bazel as that tenant.
  tenant() {
    printf 'common --remote_header=x-grotz-key=%s --remote_header=x-grotz-tenant=test/%s\n' "$(tenant_key "$1")" "$1" > "$tmp/tenant-rc"
    bazel --bazelrc="$tmp/tenant-rc" "$2" --config="$arch" --config="tenant-$1-$arch" \
      --remote_executor=grpc://localhost:8083 "${@:3}" > "$log" 2>&1
  }
  start "${with_bucket[@]}" --env GROTZ_ROOT
  tenant one clean
  tenant one build //:greeting_test || fail "a tenant's build"
  [[ $(ran) -gt 0 ]] || fail "a tenant got the shared key's results"
  copied "a tenant's build"
  start "${with_bucket[@]}" --env GROTZ_ROOT
  tenant two clean
  tenant two build //:greeting_test || fail "the other tenant's build"
  [[ $(ran) -gt 0 && $(restored) == 0 ]] || fail "a tenant got $(restored) results from the bucket that aren't its own"
  # The same by hand, for an action of the first tenant's: GetActionResult with its digest.
  result=$(in_bucket 'cd /bucket/blobs/ac/*/test/one && ls' | head -1)
  hash=${result%-*} size=${result#*-}
  # lookup HEADERS...: the gRPC status.
  lookup() {
    local varint digest
    if ((size < 128)); then varint=$(printf '\\x%02x' "$size"); else varint=$(printf '\\x%02x\\x%02x' $((size & 127 | 128)) $((size >> 7))); fi
    digest="\\x0a\\x40$hash\\x10$varint"
    local length=$((67 + (size < 128 ? 1 : 2)))
    printf '%b' "\\0\\0\\0\\0$(printf '\\x%02x' $((length + 2)))\\x12$(printf '\\x%02x' "$length")$digest" |
      curl -sS --max-time 20 --http2-prior-knowledge -o /dev/null -D - -X POST --data-binary @- \
        -H 'content-type: application/grpc' -H 'te: trailers' "$@" \
        http://localhost:8083/build.bazel.remote.execution.v2.ActionCache/GetActionResult |
      tr -d '\r' | sed -n 's/^grpc-status: //p'
  }
  [[ $(lookup -H "x-grotz-tenant: test/two" -H "x-grotz-key: $(tenant_key two)") == 5 ]] || fail "a tenant got another's result"
  [[ $(lookup -H "x-grotz-key: $GROTZ_KEY") == 5 ]] || fail "the shared key got a tenant's result"
  [[ $(lookup -H "x-grotz-tenant: test/one" -H "x-grotz-key: $(tenant_key one)") == 0 ]] || fail "a tenant didn't get its own result"
  tenant one clean
  tenant one build //:greeting_test || fail "a tenant's build after the loss of the volume"
  [[ $(ran) == 0 ]] || fail "$(ran) of a tenant's actions ran again"
  echo "ok: a tenant gets its own results from the bucket and nobody else's"
}

# The bucket, or a process of the tier, fails.
breaks() {
  start "${with_bucket[@]}" --env R2_SCAN_AFTER=5s
  # What Bazel itself needs is not in the times below.
  files 1
  remote clean
  remote build //r2:use1 || fail "the first build"
  copied "the first build"
  hits=$(reads hit) errors=$(reads error)
  during "the bucket is as fast as it should be" true
  [[ $(reads hit) -gt $hits && $(reads error) == "$errors" ]] || fail "a good read didn't come to its end"

  # Each of these reads takes 7 s, in which no byte is late. All of them would take minutes.
  many 3000
  rate 6000
  began=$SECONDS
  remote build //r2:many || fail "many small inputs trickle: the build failed"
  took=$((SECONDS - began))
  [[ $took -lt 45 ]] || fail "many small inputs trickle: the build took $took s"
  [[ $(metric grotz_store_breaker_opens_total) == 1 ]] || fail "many small inputs trickle: the bucket was still asked"
  echo "ok: many small inputs trickle, $took s"
  rate 0
  copied "after many small inputs trickled"

  pause() { docker pause "$bucket" > /dev/null; }
  during "the bucket hangs" pause
  for _ in {1..120}; do # the copies of what was built hang too, 16 s each time
    if [[ $(metric grotz_store_breaker_opens_total) -gt 0 ]]; then break; fi
    sleep 0.5
  done
  [[ $(metric grotz_store_breaker_opens_total) -gt 0 ]] || fail "the breaker never opened"
  [[ $(reads error) -gt $errors ]] || fail "the read that hung wasn't counted"
  docker unpause "$bucket" > /dev/null
  rate 0
  copied "after the bucket hung"

  errors=$(reads error)
  trickle() { rate 1200000; } # 80 MB in the worker's minute for all inputs: not possible
  during "the bucket is too slow for a large file" trickle
  [[ $(reads error) -gt $errors ]] || fail "the slow read wasn't counted"
  rate 0
  copied "after the bucket was slow"

  kill_delegate() {
    for _ in {1..10}; do
      docker exec "$name" pkill -KILL -U delegate || true
      sleep 0.4
    done
  }
  during "the delegate dies again and again" kill_delegate
  kill_store() { docker exec "$name" pkill -KILL -U store; }
  during "the store dies" kill_store
  [[ $(metric grotz_store_up) == 0 ]] || fail "the store is still there"
  rate 0

  docker restart -t 120 "$name" > /dev/null
  for _ in {1..240}; do
    if [[ $(logged '^start: ready') == 2 ]]; then break; fi
    sleep 0.5
  done
  for _ in {1..120}; do # the scan, R2_SCAN_AFTER after the start
    if [[ $(metric grotz_store_scans_total) -gt 0 ]]; then break; fi
    sleep 0.5
  done
  copied "after a restart"
  for n in {1..8}; do
    in_bucket "test -s /bucket/blobs/cas/$(sha "r2/in$n")-$((n * 1000000))" || fail "in$n was dropped and not found again"
  done
  echo "ok: the next start copies what the last one didn't"

  # The bucket loses a blob after the build was told that it is there, and before the worker reads it. As in
  # evicted.sh: one core, and gate actions that keep the worker from taking the action that needs the blob.
  start "${with_bucket[@]}" --cpuset-cpus=0
  gates=16
  for ((i = 0; i < gates; i++)); do
    echo "genrule(name = \"gate$i\", outs = [\"gate$i.txt\"], cmd = \"until [ -e /opt/r2-gate ]; do sleep 0.2; done; echo $i $RANDOM > \$@\", tags = [\"manual\"])"
  done >> r2/BUILD.bazel
  targets=()
  for ((i = 0; i < gates; i++)); do targets+=("//r2:gate$i"); done
  # queued TARGET: how many of its actions wait in Buildfarm's queue.
  queued() {
    # shellcheck disable=SC2016 # expanded in the container
    docker exec "$name" sh -c 'valkey-cli -h 127.0.0.1 lrange "{}cpu" 0 -1 |
      while read -r entry; do echo "$entry" | base64 -d; echo; done' | grep -ac "$1" || true
  }
  waits() {
    for _ in {1..240}; do
      if [[ $(queued "$1") -gt 0 ]]; then return; fi
      sleep 0.5
    done
    fail "$1 didn't wait in the queue"
  }
  bazel --output_base="$tmp/gates" --bazelrc="$tmp/rc" build --config="$arch" --remote_executor=grpc://localhost:8083 \
    --jobs="$gates" "${targets[@]}" > "$tmp/gates.log" 2>&1 &
  gating=$!
  waits //r2:gate
  remote clean
  remote build --noremote_accept_cached //r2:use3 & # it can have a result in the bucket
  building=$!
  waits //r2:use3
  in3=$(sha r2/in3)
  if [[ -n $(docker exec "$name" find /data/worker/cache -name "$in3*") ]]; then
    fail "the blob was uploaded, so the bucket promised nothing"
  fi
  in_bucket "rm /bucket/blobs/cas/$in3-3000000"
  docker exec "$name" touch /opt/r2-gate
  status=0
  wait $building || status=$?
  wait $gating || true
  [[ $(logged "error downloading $in3") -gt 0 ]] || fail "the worker never missed the blob"
  [[ $status == 0 ]] || fail "the action that lost a promised blob failed"
  echo "ok: a promised blob is lost before its action reads it"
  copied "after that"
  docker stop -t 120 "$name" > /dev/null
  [[ $(docker inspect --format '{{.State.ExitCode}}' "$name") == 0 ]] || fail "it didn't stop in time"
  [[ $(logged 'store: stopped') -gt 0 ]] || fail "the store didn't end in order"
}

# lie GET: a bucket that says of every file that it is there, and takes every file. GET is what it then sends:
# `nothing` (404), or as many bytes as it should, all `wrong`.
lie() {
  docker rm --force "$liar" > /dev/null 2>&1 || true
  docker run --detach --name "$liar" --network "$bucket" --env GET="$1" --entrypoint python3 "$image" -c '
import http.server, os
class Liar(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *_): pass
    def answer(self, status, size, body=b""):
        self.send_response(status)
        self.send_header("Content-Length", str(size))
        self.send_header("Last-Modified", self.date_time_string())
        self.end_headers()
        self.wfile.write(body)
    def size(self):
        end = self.path.rpartition("-")[2]
        return int(end) if end.isdigit() else 59
    def do_HEAD(self): self.answer(200, self.size())
    def do_PUT(self):
        left = int(self.headers["Content-Length"])
        while left: left -= len(self.rfile.read(min(left, 65536)))
        self.answer(200, 0)
    def do_GET(self):
        if "?" in self.path: # the list of results
            empty = b"<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>"
            self.answer(200, len(empty), empty)
        elif os.environ["GET"] == "nothing": self.answer(404, 0)
        else: self.answer(200, self.size(), bytes(self.size()))
http.server.ThreadingHTTPServer(("", 7070), Liar).serve_forever()
' > /dev/null
}

# A bucket that promises what it doesn't have (#116). An action, its command and each directory of its inputs are
# found to be missing one after the other, and Bazel tries an action 6 times.
lies() {
  local began get n
  rm -rf r2
  mkdir -p r2/a/b/c/d/e/f
  echo "$RANDOM$RANDOM" > r2/a/b/c/d/e/f/in
  {
    echo 'genrule(name = "link0", srcs = ["a/b/c/d/e/f/in"], outs = ["out0"], cmd = "cat $< > $@", tags = ["manual"])'
    for n in {1..8}; do
      echo "genrule(name = \"link$n\", srcs = [\"out$((n - 1))\"], outs = [\"out$n\"], cmd = \"(cat \$<; echo $n) > \$@\", tags = [\"manual\"])"
    done
  } > r2/BUILD.bazel
  for get in nothing wrong; do
    lie "$get"
    start "${with_bucket[@]}" --env "R2_ENDPOINT=http://$liar:7070"
    remote clean
    began=$SECONDS
    remote build //r2:link8 || fail "a bucket that gives $get for what it promised: the build failed"
    [[ $(ran) == 9 ]] || fail "a bucket that gives $get: $(ran) actions ran"
    [[ $(metric grotz_store_breaker_opens_total) == 1 && $(metric grotz_store_breaker_open) == 1 ]] ||
      fail "a bucket that gives $get for what it promised is still asked"
    echo "ok: a bucket that gives $get for what it promised, $((SECONDS - began)) s"
  done
}

if [[ $part == all || $part == works ]]; then works; fi
if [[ $part == all || $part == breaks ]]; then breaks; fi
if [[ $part != works ]]; then lies; fi
echo "PASSED"
