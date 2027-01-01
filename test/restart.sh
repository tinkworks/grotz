#!/bin/bash
# Does a build live through a restart of the machine while its steps run there? By hand, not in CI: it
# takes some minutes. Needs Docker and bazelisk (as `bazel`). Starts IMAGE, builds 12 steps that sleep 15 to
# 26 s, each between two short ones, and 14 s into each build stops the machine, waits GAP seconds and starts it again.
# Prints a line for each GAP, and ends with 1 if a build failed. BAZEL_FLAGS go to every build. With EMPTY=1 the machine
# starts with an empty cache, as after the deploy of a new image: what the first steps made is gone, and the steps that
# are made again need it.
#
#   BAZEL_FLAGS="--remote_retries=12" EMPTY=1 test/restart.sh IMAGE amd64|arm64 GAP...
set -euo pipefail

if (($# < 3)); then
  sed -n '2,/^set/{/^#/p;}' "$0" >&2
  exit 2
fi
image=$1
arch=$2
shift 2
read -r -a flags <<< "${BAZEL_FLAGS:-}"
name=grotz-restart-$$ # so that it can remove nothing of another run
port=8097
running=
key=$(openssl rand -hex 32)
work=$(mktemp -d)
cleanup() {
  if [[ -n $running ]]; then kill "$running" 2> /dev/null || true; fi
  docker rm --force "$name" > /dev/null 2>&1 || true
  docker volume rm "$name" > /dev/null 2>&1 || true
  (cd "$work/project" && bazel --nohome_rc --output_base="$work/base" shutdown) > /dev/null 2>&1 || true
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
mkdir "$work/project"
trap cleanup EXIT

here=$(cd "$(dirname "$0")" && pwd)
(cd "$here/project" && git ls-files -z | tar -c --null -T - | tar -x -C "$work/project")
cat >> "$work/project/BUILD.bazel" <<'STEPS'

[genrule(
    name = "first%d" % i,
    outs = ["first%d.out" % i],
    cmd = "echo $$GROTZ_SALT > $@",
) for i in range(12)]

[genrule(
    name = "step%d" % i,
    srcs = ["first%d.out" % i],
    outs = ["step%d.out" % i],
    cmd = "sleep %d; cat $< > $@" % (15 + i),
) for i in range(12)]

[genrule(
    name = "last%d" % i,
    srcs = ["first%d.out" % i, "step%d.out" % i],
    outs = ["last%d.out" % i],
    cmd = "cat $(SRCS) > $@",
) for i in range(12)]
STEPS
steps=()
for i in {0..11}; do steps+=("//:last$i"); done
# Takes the place of the shell that calls it, so that a build in the background can be stopped.
build() {
  cd "$work/project"
  exec bazel --nohome_rc --output_base="$work/base" build --config="$arch" --jobs=12 \
    --remote_executor="grpc://localhost:$port" --remote_header="x-grotz-key=$key" --spawn_strategy=remote \
    --subcommands "$@" "${steps[@]}"
}
# ready COUNT: waits until the machine has been ready COUNT times.
ready() {
  for _ in {1..240}; do
    if [[ $(docker logs "$name" 2>&1 | grep -c '^start: ready') -ge $1 ]]; then return 0; fi
    sleep 0.5
  done
  echo "test/restart.sh: the machine is not ready" >&2
  exit 1
}

docker run --detach --name "$name" --privileged --mount "type=volume,src=$name,dst=/data" \
  --env "GROTZ_KEY=$key" --publish "127.0.0.1:$port:8080" --stop-timeout 120 "$image" > /dev/null
starts=1
ready "$starts"
(build --nobuild) > /dev/null 2>&1 # what Bazel fetches first is not part of it
failed=0
for gap in "$@"; do
  # A new value for each build, so that no step is in the cache.
  build --action_env=GROTZ_SALT="$(openssl rand -hex 8)" ${flags[@]+"${flags[@]}"} > "$work/build.log" 2>&1 &
  running=$!
  sleep 14
  if ! kill -0 "$running" 2> /dev/null; then
    cat "$work/build.log" >&2
    echo "test/restart.sh: the build ended before the machine was stopped" >&2
    exit 1
  fi
  # A long step begins once the first one before it is done, so there is something to lose.
  begun=$(grep -oE '^SUBCOMMAND: # .*//:step[0-9]+ ' "$work/build.log" | sort -u | wc -l || true)
  if ((begun != 12)); then
    cat "$work/build.log" >&2
    echo "test/restart.sh: only $begun of 12 long steps had begun" >&2
    exit 1
  fi
  from=$SECONDS
  docker stop --time 120 "$name" > /dev/null
  sleep "$gap"
  if [[ -n ${EMPTY:-} ]]; then
    # start.sh compares this with the image's own id.
    docker run --rm --entrypoint bash --volume "$name:/data" "$image" -c 'test -s /data/clean && echo another > /data/clean'
  fi
  docker start "$name" > /dev/null
  starts=$((starts + 1))
  ready "$starts"
  away=$((SECONDS - from))
  # The first start of a new volume says so too.
  emptied=$(docker logs "$name" 2>&1 | grep -c 'so the cache starts empty')
  expected=1
  if [[ -n ${EMPTY:-} ]]; then expected=$starts; fi
  if ((emptied != expected)); then
    echo "test/restart.sh: the cache started empty $emptied times in $starts starts" >&2
    exit 1
  fi
  if wait "$running"; then result=passed; else result=failed failed=1; fi
  running=
  # Not "remote cache hit". Steps that ran twice count twice.
  ran=$(grep -E ' processes: ' "$work/build.log" | tail -1 || true)
  remote=$(grep -oE '[0-9]+ remote[,.]' <<< "$ran" | grep -oE '[0-9]+' || echo 0)
  if [[ $result == passed ]] && [[ $remote -lt 12 || $ran =~ sandbox|local|worker ]]; then
    cat "$work/build.log" >&2
    echo "test/restart.sh: not every step ran on the machine" >&2
    exit 1
  fi
  echo "away $away s: $result ($(grep -oE 'Elapsed time: [0-9.]+s' "$work/build.log" || true))"
  if [[ $result == failed ]]; then grep -m1 ERROR "$work/build.log" >&2 || true; fi
done
((failed == 0))
