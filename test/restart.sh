#!/bin/bash
# Does a build live through a restart of the machine while its steps run there? By hand, not in CI: it
# takes some minutes. Needs Docker and bazelisk (as `bazel`). Starts IMAGE, builds 12 steps that sleep 15 to
# 26 s, and 14 s into each build stops the machine, waits GAP seconds and starts it again. Prints a line for
# each GAP. BAZEL_FLAGS go to every build.
#
#   BAZEL_FLAGS="--remote_retries=12" test/restart.sh IMAGE amd64|arm64 GAP...
set -euo pipefail

image=$1
arch=$2
shift 2
read -r -a flags <<< "${BAZEL_FLAGS:-}"
name=grotz-restart
port=8097
key=$(openssl rand -hex 32)
work=$(mktemp -d)
cleanup() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  docker volume rm "$name" > /dev/null 2>&1 || true
  (cd "$work/project" && bazel --output_base="$work/base" shutdown) > /dev/null 2>&1 || true
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
mkdir "$work/project"
trap cleanup EXIT

here=$(cd "$(dirname "$0")" && pwd)
(cd "$here/project" && git ls-files -z | tar -c --null -T - | tar -x -C "$work/project")
cat >> "$work/project/BUILD.bazel" <<'STEPS'

[genrule(
    name = "step%d" % i,
    outs = ["step%d.out" % i],
    cmd = "sleep %d; echo $$GROTZ_SALT > $@" % (15 + i),
) for i in range(12)]
STEPS
steps=()
for i in {0..11}; do steps+=("//:step$i"); done
build() {
  (cd "$work/project" && bazel --output_base="$work/base" build --config="$arch" --jobs=12 \
    --remote_executor="grpc://localhost:$port" --remote_header="x-grotz-key=$key" --spawn_strategy=remote \
    "$@" "${steps[@]}")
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
build --nobuild > /dev/null 2>&1 # what Bazel fetches first is not part of it
for gap in "$@"; do
  build --action_env=GROTZ_SALT="$gap" ${flags[@]+"${flags[@]}"} > "$work/build.log" 2>&1 &
  running=$!
  sleep 14
  from=$SECONDS
  docker stop --time 120 "$name" > /dev/null
  sleep "$gap"
  docker start "$name" > /dev/null
  starts=$((starts + 1))
  ready "$starts"
  away=$((SECONDS - from))
  if wait "$running"; then result=passed; else result=failed; fi
  echo "away $away s: $result ($(grep -oE 'Elapsed time: [0-9.]+s' "$work/build.log" || true))"
  if [[ $result == failed ]]; then grep -m1 ERROR "$work/build.log" >&2 || true; fi
done
