#!/bin/bash
# Runs Valkey, Buildfarm and the proxy, each as its own user, and stops them in an order that keeps
# the cache. `proxy listen` starts this in a network namespace that nothing outside can reach.
# The executor role (#29, #37) is dispatched by entrypoint.sh, before that namespace.
set -euo pipefail

if [[ ${ROLE:-main} != main ]]; then echo "start: ROLE must be main here; the executor is entrypoint.sh's" >&2; exit 1; fi

# HISTORY_FD and HISTORY_PID are there when DATABASE_URL is: the pipe to `proxy history`, which
# `proxy listen` started outside the namespace (proxy/history.go). Only `proxy serve` writes to it.
history_fd=${HISTORY_FD:-}
history_pid=${HISTORY_PID:-}
# WAKE_FD is there when EXECUTORS is: the pipe to `proxy wake` (proxy/scale.go). Only `proxy serve`
# writes to it.
wake_fd=${WAKE_FD:-}
# RESULTS_FD and RESULTS_PID are there when all of RESULTS_* are set: the pipe to `proxy results`
# (proxy/results.go). Only `proxy serve` writes to it.
results_fd=${RESULTS_FD:-}
results_pid=${RESULTS_PID:-}
# DELEGATE_FD and STORE_PID are there when the cache has a second tier in a bucket (#67): the open port of
# `proxy delegate` (proxy/delegate.go), which is started below, and `proxy store` (proxy/store.go), which
# `proxy listen` started outside the namespace.
delegate_fd=${DELEGATE_FD:-}
store_pid=${STORE_PID:-}
# PRIVATE_FDS is there when PRIVATE_PORTS is: the private link's open ports, "port=descriptor,..."
# (proxy/private.go). Only `proxy serve` takes connections from them.
private_fds=${PRIVATE_FDS:-}

# Only `proxy serve` gets these two (below): every tenant's key can be derived from the first.
export -n GROTZ_ROOT GROTZ_REVOKED

# close_ports: closes the open ports, the public one and those of the private link.
close_ports() {
  local spec fd
  exec {LISTENER_FD}>&-
  for spec in ${private_fds//,/ }; do
    fd=${spec#*=}
    exec {fd}>&-
  done
}
# run USER COMMAND...: with an empty environment (this one holds the key), without the open ports and
# without the pipes to the history, the executors and the results.
run() {
  local user=$1
  shift
  close_ports
  if [[ -n $delegate_fd ]]; then exec {delegate_fd}>&-; fi
  if [[ -n $history_fd ]]; then exec {history_fd}>&-; fi
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  if [[ -n $results_fd ]]; then exec {results_fd}>&-; fi
  exec env -i PATH="$PATH" LANG=C.UTF-8 setpriv --reuid "$user" --regid "$user" --clear-groups "$@"
}
redis() { timeout 60 valkey-cli -h 127.0.0.1 "$@"; }

# /data/clean is there only after an orderly stop, and names the image that wrote the cache.
# Without it, start empty:
# - After a crash of the machine, a file may be cut short. Buildfarm doesn't flush what it stores or
#   check it when it starts, so it would give the file to an action as if it were whole.
# - Another image can have another compiler in /usr/bin. Actions don't name it as an input, so old
#   results would pass for new ones.
# - If a start failed, the cache may be why, and the next start would fail too.
# So the marker goes before anything uses the cache, and only an orderly stop puts it back.
#
# One line for each start: when, what became of the cache, and how the machine ended before it (#146). An end that
# left no word is a crash, of the machine or of this script. Neither file may ever keep the machine from starting.
starts=/data/starts.log
last_end=/data/last-end
noted=
note_end() { { echo "$1" > "$last_end"; } 2> /dev/null || true; }
note_start() {
  { echo "$(date -u +%FT%TZ) cache=$1 before=$2" >> "$starts"; } 2> /dev/null || true
  noted=yes
  rm -f "$last_end" || true
  if [[ $(wc -l < "$starts" 2> /dev/null || echo 0) -gt 2000 ]]; then
    { tail -n 1000 "$starts" > "$starts.new" && mv "$starts.new" "$starts"; } 2> /dev/null || true
  fi
  sync -f /data || true
}
# Until the line is written nothing has changed, and the next start finds the same.
trap 'if [[ -n $noted ]]; then note_end "stopped while it started"; fi; exit 0' TERM INT
image=$(cat /etc/image-id)
mark_clean() { echo "$image" > /data/clean && sync -f /data; }
whole=
before=
if [[ -f /data/clean && $(cat /data/clean) == "$image" ]]; then whole=yes; fi
if [[ -e $last_end ]]; then
  before=$(cat "$last_end" 2> /dev/null || true)
  # A full volume takes the file and not the words.
  before=${before:-"an end that couldn't write down why"}
elif [[ -f /data/clean ]]; then before="orderly stop"
elif [[ -f $starts ]]; then before="crash, no word of why"
else before="nothing known"; fi
if [[ -f /data/clean && -z $whole ]]; then before+=", and another image"; fi
# Before the cache is emptied, which takes a while: a stop in that time must not hide what came before.
if [[ -n $whole ]]; then note_start kept "$before"; else note_start emptied "$before"; fi
echo "start: before this: $before"
if [[ -n $whole ]]; then
  # Until Buildfarm runs, nothing changes the cache.
  trap 'mark_clean || note_end "a stop that couldn'"'"'t save the cache"; exit 0' TERM INT
fi
rm -f /data/clean
sync -f /data
if [[ -z $whole ]]; then
  echo "start: no orderly stop by this image before this, so the cache starts empty"
  rm -rf /data/redis /data/worker
fi
# What interrupted actions left.
rm -rf /data/worker/shard
install -d -o redis -g redis -m 700 /data/redis
install -d -o buildfarm -g buildfarm -m 755 /data/worker
# The worker's list of its files. The worker deletes it when it has read it, and writes it again only when
# it stops. This is for a stop before that (save).
list=/data/worker/cache/lru.txt
last_list=/data/lru.txt
rm -f "$last_list"
if [[ -f $list ]]; then ln "$list" "$last_list"; fi
# Records of calls that stood still (proxy/watch.go), and what Buildfarm's threads did then. They
# explain a failure, so they stay when the cache goes.
install -d -o keycheck -g keycheck -m 700 /data/records
install -d -o root -g keycheck -m 750 /data/dumps
install -d -o buildfarm -g buildfarm -m 700 /data/jvm

# Valkey saves once, on an orderly stop (below). Losing an entry is a miss.
run redis --bounding-set=-all --no-new-privs valkey-server --bind 127.0.0.1 --dir /data/redis \
  --save '' --appendonly no --maxmemory 512mb --maxmemory-policy volatile-lru &
redis_pid=$!
# run_delegate: starts `proxy delegate` again whenever it ends. Its port is open already and stays open
# here, so a call that comes while there is no delegate waits for the next one, and is never refused: the
# server would forget its only worker.
run_delegate() {
  set +e
  close_ports
  if [[ -n $history_fd ]]; then exec {history_fd}>&-; fi
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  if [[ -n $results_fd ]]; then exec {results_fd}>&-; fi
  while true; do
    env -i PATH="$PATH" DELEGATE_FD="$delegate_fd" \
      setpriv --reuid delegate --regid delegate --clear-groups --bounding-set=-all --no-new-privs proxy delegate
    echo "start: the delegate ended; starting it again"
    sleep 0.1
  done
}
# Buildfarm's settings. With a second tier, the delegate is a storage behind the cache. It is read-only,
# because Buildfarm would fill another one with each file it evicts, while it holds the cache's lock.
config=/etc/buildfarm.yml
delegate_pid=
if [[ -n $delegate_fd ]]; then
  config=/run/buildfarm.yml
  sed '/^      maxSizePercent: /a\    - type: GRPC\n      target: 127.0.0.1:9092\n      readonly: true' \
    /etc/buildfarm.yml > "$config"
  run_delegate &
  delegate_pid=$!
fi
# Seconds. Whatever hangs, the machine must not stay awake for it.
start_limit=300
stop_limit=100 # less than kill_timeout in fly.toml
until [[ $(redis ping 2>&1) == PONG ]]; do
  if [[ ! -d /proc/$redis_pid || $SECONDS -ge $start_limit ]]; then
    echo "start: Valkey doesn't answer, so the next start is empty"
    note_end "Valkey didn't answer"
    exit 1
  fi
  sleep 0.05
done

# How to end Buildfarm. A worker that is told to stop while it starts waits for ever. Until it has taken
# a call there is nothing to finish, so kill it.
end_buildfarm=KILL
# Ends everything and saves what keeps the cache. Any step that fails leaves out the marker.
save() {
  pkill -U keycheck || true
  # The server, the worker and, because it would wait for them, its running actions: the sandbox
  # keeps the worker as its real user.
  while pkill -"$end_buildfarm" -U buildfarm; do sleep 0.5; done
  # A worker that was still starting has written no list, but the last one is still right.
  if [[ $end_buildfarm == KILL && ! -f $list && -f $last_list ]]; then mv "$last_list" "$list"; fi
  # Keep only results. What was queued or running belongs to builds that are gone, and the worker
  # lists its files again when it starts.
  redis --scan | { grep -v '^ActionCache:' || true; } | xargs -r -d '\n' valkey-cli -h 127.0.0.1 unlink | tail -1
  # Valkey gives the dump its name when it is whole, so without the old one, its being there says that
  # this save worked.
  rm -f /data/redis/dump.rdb
  redis shutdown save
  # Without the list, the next start would have to read every file to know that it is whole. That takes
  # longer than a start may for a big cache, and an empty one costs less.
  [[ -f /data/redis/dump.rdb && -f $list ]] && sync -f /data && mark_clean
}
# alive PID: it runs (a zombie has ended).
alive() {
  local state
  [[ -r /proc/$1/stat ]] && read -r _ _ state _ < "/proc/$1/stat" 2> /dev/null && [[ $state != Z ]]
}
# The proxy has ended, so once this copy of each pipe is closed, the history and the results read the
# end, send what they have left and end. At the same time the store copies what still waits to the bucket.
# They get 15 s together (stop_limit + 15 < kill_timeout), and never change how this ends.
end_children() {
  local limit=$((SECONDS + 15))
  # Buildfarm has ended, so nothing needs the delegate.
  if [[ -n $delegate_pid ]]; then
    kill "$delegate_pid" 2> /dev/null || true
    pkill -KILL -U delegate || true
  fi
  # `proxy wake` ends when its pipe does; it holds nothing to save.
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  if [[ -n $history_fd ]]; then exec {history_fd}>&-; fi
  if [[ -n $results_fd ]]; then exec {results_fd}>&-; fi
  if [[ -n $store_pid ]]; then kill -TERM "$store_pid" 2> /dev/null || true; fi
  end_child "$history_pid" "$limit" "the history didn't end in 15 s; its last calls are lost"
  end_child "$results_pid" "$limit" "the results didn't end in 15 s; the last pages are lost"
  end_child "$store_pid" "$limit" "the store didn't end in 15 s; it copies the rest after the next start"
}
# end_child PID LIMIT MESSAGE: waits for it until LIMIT, then kills it.
end_child() {
  [[ -n $1 ]] || return 0
  while alive "$1" && [[ $SECONDS -lt $2 ]]; do sleep 0.1; done
  if alive "$1"; then
    echo "start: $3"
    kill -KILL "$1" 2> /dev/null || true
  fi
}
# stop STATUS: ends with STATUS even if saving fails, because a failure would start the machine again.
stop() {
  trap '' TERM INT
  echo "start: stopping"
  if [[ -n $threads_pid ]]; then kill "$threads_pid" 2> /dev/null || true; fi
  save &
  local saver=$! limit=$((SECONDS + stop_limit))
  while [[ -d /proc/$saver && $SECONDS -lt $limit ]]; do sleep 0.1; done
  if [[ -d /proc/$saver ]]; then
    # The saver first, so that it can't go on and call the cache clean.
    kill -KILL "$saver" || true
    echo "start: still running after $stop_limit s:"
    ps -o user,etimes,stat,args -U redis,buildfarm,keycheck | cut -c1-150 || true
    pkill -KILL -U redis,buildfarm,keycheck || true
  elif wait "$saver"; then
    echo "start: stopped, cache kept"
    end_children || true
    exit "$1"
  fi
  echo "start: stopped, but the cache could not be saved, so the next start is empty"
  note_end "${ended_by:+$ended_by, and }a stop that couldn't save the cache"
  end_children || true
  exit "$1"
}
threads_pid=
ended_by= # what ended by itself, if that is why this stops
trap 'stop 0' TERM INT

# threads NAME PID: writes down what the threads of a JVM are doing. The image has no jcmd, but a JVM
# prints that on QUIT, to its output and to its LogFile.
threads() {
  local name=$1 pid=$2 log=/data/jvm/$1.log out before
  out=/data/dumps/$(date -u +%Y%m%dT%H%M%SZ)-$name.txt
  before=$(stat --format %s "$log")
  kill -QUIT "$pid"
  for _ in {1..20}; do
    sleep 0.5
    if grep -q '^JNI global ref' < <(tail -c "+$((before + 1))" "$log"); then break; fi
  done
  sleep 1 # a deadlock's report comes after that line
  {
    ps -o pid,stat,etimes,time,rss,nlwp,args -p "$pid" | cut -c1-150
    # As the user that owns it, so that a link in its place leads nowhere new.
    (run buildfarm --bounding-set=-all --no-new-privs tail -c "+$((before + 1))" "$log")
  } > "$out.part"
  mv "$out.part" "$out"
}
# watch_threads: does that when the proxy asks (askForThreads), at most every 2 minutes, and keeps the
# last 20 files. Nothing in here may end the machine, so the `wait` below leaves it out.
watch_threads() {
  set +e
  close_ports
  if [[ -n $delegate_fd ]]; then exec {delegate_fd}>&-; fi
  if [[ -n $history_fd ]]; then exec {history_fd}>&-; fi
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  if [[ -n $results_fd ]]; then exec {results_fd}>&-; fi
  touch /data/dumps/.taken
  local next=0 old
  while true; do
    sleep 2
    if [[ /data/records/want-threads -nt /data/dumps/.taken && $SECONDS -ge $next ]]; then
      next=$((SECONDS + 120))
      touch /data/dumps/.taken
      threads server "$server_pid"
      threads worker "$worker_pid"
      for old in $(find /data/dumps -name '*.txt' | sort | head -n -20); do rm -f "$old"; done
    fi
  done
}

# Both of Java's compilers, as by default: only the second one uses the processor's instructions for SHA-256. With
# the first alone (-XX:TieredStopAtLevel=1) every upload and every output was hashed at 100 MB/s, not 1500.
java=(java -XX:+UseSerialGC -XX:ErrorFile=/data/jvm/hs_err_%p.log -XX:+ExitOnOutOfMemoryError
  -XX:+UnlockDiagnosticVMOptions -XX:+LogVMOutput)
# The network's buffers are outside the heap, and by default get as much as the heap. 1000 uploads at once
# ran out of 2 GB; fly.toml lets 2000 calls in.
run buildfarm --bounding-set=-all --no-new-privs "${java[@]}" -Xmx2g -XX:MaxDirectMemorySize=6g \
  -XX:LogFile=/data/jvm/server.log -Djava.util.logging.config.file=/etc/server-logging.properties \
  -jar /opt/buildfarm-server.jar "$config" &
server_pid=$!
# No --no-new-privs: the worker starts the sandbox, which is setuid root.
run buildfarm "${java[@]}" -Xmx6g -XX:LogFile=/data/jvm/worker.log \
  -Djava.util.logging.config.file=/etc/worker-logging.properties \
  -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar "$config" \
  --prometheus_port=9090 &
worker_pid=$!

# Take calls only when the worker has listed its files. Until then they wait on the open port. The
# worker opens its metrics port when it is done. It registered as read-only before that and would
# correct it 10 s later, at every wake-up, so correct it here: read_only is field 5 of the
# registration (a protocol buffer), and the last value of a field counts.
ready() {
  local registration
  (: < /dev/tcp/127.0.0.1/8980 && : < /dev/tcp/127.0.0.1/9090) 2> /dev/null || return
  registration=$(redis hget Workers_storage 127.0.0.1:8981)
  [[ -n $registration ]] || return
  redis hset Workers_storage 127.0.0.1:8981 \
    "$({ base64 -d <<< "$registration" && printf '\050\000'; } | base64 -w0)" > /dev/null
}
until ready; do
  for pid in "$redis_pid" "$server_pid" "$worker_pid"; do
    if [[ ! -d /proc/$pid || $SECONDS -ge $start_limit ]]; then
      echo "start: not ready after $SECONDS s, so the next start is empty"
      note_end "not ready after $SECONDS s"
      exit 1 # not `stop`, which would keep the cache
    fi
  done
  sleep 0.1
done
end_buildfarm=TERM
rm -f "$last_list" # from here on the cache changes
(
  if [[ -n $delegate_fd ]]; then exec {delegate_fd}>&-; fi
  GROTZ_ROOT=${GROTZ_ROOT:-} GROTZ_REVOKED=${GROTZ_REVOKED:-} \
    exec setpriv --reuid keycheck --regid keycheck --clear-groups --bounding-set=-all --no-new-privs proxy serve
) &
proxy_pid=$!
watch_threads &
threads_pid=$!
echo "start: ready after $SECONDS s"

# The proxy ends with 0 when nobody has called for a while; then the machine stops until the next
# call. Anything else that ends is a failure, and Fly starts the machine again.
status=0
wait -n -p ended "$redis_pid" "$server_pid" "$worker_pid" "$proxy_pid" || status=$?
if [[ $status == 0 && ${ended:-} == "$proxy_pid" ]]; then
  stop 0
fi
case ${ended:-} in
  "$redis_pid") ended_by=Valkey ;;
  "$server_pid") ended_by="Buildfarm's server" ;;
  "$worker_pid") ended_by="Buildfarm's worker" ;;
  "$proxy_pid") ended_by="the proxy" ;;
  *) ended_by=something ;;
esac
ended_by+=" ended with $status"
echo "start: something ended that shouldn't have: $ended_by"
note_end "$ended_by"
stop 1
