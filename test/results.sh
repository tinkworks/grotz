#!/bin/bash
# Build results, with a local S3 server in place of R2: a failed build's page names the target and shows its
# error, and not the key; a finished page stays; and builds pass while the bucket is gone. Needs Docker, curl
# and bazelisk (as `bazel`).
#
#   test/results.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-results
# The S3 gateway of Versity, over a directory. v1.12.0.
s3=versity/versitygw@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
RESULTS_SECRET_ACCESS_KEY=$(openssl rand -hex 20)
RESULTS_ACCESS_KEY_ID=results-test
RESULTS_BUCKET=pages
RESULTS_ENDPOINT=http://$name-s3:7070
export GROTZ_KEY RESULTS_SECRET_ACCESS_KEY RESULTS_ACCESS_KEY_ID RESULTS_BUCKET RESULTS_ENDPOINT
tmp=$(mktemp -d)
remove() {
  docker rm --force "$name" "$name-s3" > /dev/null 2>&1 || true
  docker volume rm "$name" > /dev/null 2>&1 || true
  docker network rm "$name" > /dev/null 2>&1 || true
  rm -rf results
}
cleanup() {
  remove
  bazel --output_base="$tmp/base" shutdown 2> /dev/null || true
  chmod -R u+w "$tmp" 2> /dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT
fail() {
  if [[ -f $tmp/log ]]; then tail -20 "$tmp/log" >&2; fi
  docker logs "$name" 2>&1 | grep -E '^(proxy|start|entrypoint): |Error' | cut -c1-300 | tail -20 >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
# logged PATTERN: the machine's log has it. Not grep -q, which would end `docker logs` with an error.
logged() { [[ $(docker logs "$name" 2>&1 | grep -c -- "$1") -gt 0 ]]; }

remove
docker network create "$name" > /dev/null
ROOT_ACCESS_KEY=$RESULTS_ACCESS_KEY_ID ROOT_SECRET_KEY=$RESULTS_SECRET_ACCESS_KEY \
  docker run --detach --name "$name-s3" --network "$name" --publish 127.0.0.1:8086:7070 \
  --env ROOT_ACCESS_KEY --env ROOT_SECRET_KEY --entrypoint sh "$s3" \
  -c "mkdir -p /tmp/s3/$RESULTS_BUCKET && exec versitygw --port :7070 --region auto posix /tmp/s3" > /dev/null
docker run --detach --name "$name" --privileged --network "$name" --volume "$name:/data" --env GROTZ_KEY --env RESULTS_ENDPOINT \
  --env RESULTS_BUCKET --env RESULTS_ACCESS_KEY_ID --env RESULTS_SECRET_ACCESS_KEY \
  --publish 127.0.0.1:8085:8080 --stop-timeout 120 "$image" > /dev/null
for _ in {1..240}; do
  if logged '^start: ready'; then break; fi
  sleep 0.5
done
logged '^start: ready' || fail "not ready"

mkdir results
cat > results/BUILD.bazel <<'TARGETS'
genrule(
    name = "fails",
    outs = ["never"],
    cmd = "echo 'the reason it fails' >&2; echo 'password=made-up-password' >&2; exit 3",
)

genrule(
    name = "works",
    outs = ["works.txt"],
    cmd = "echo $$GROTZ_SALT > $@",
)
TARGETS

# The flags are the README's, and everything that could print the key: the options that Bazel repeats, and
# the failed command with its environment.
cat > "$tmp/rc" <<RC
common --remote_header=x-grotz-key=$GROTZ_KEY
common --bes_header=x-grotz-key=$GROTZ_KEY
common --bes_backend=grpc://localhost:8085
common --bes_results_url=https://results.example/t/legacy/legacy/
common --bes_upload_mode=nowait_for_upload_complete
common --bes_timeout=10s
common --announce_rc --verbose_failures --action_env=GROTZ_SALT=$GROTZ_KEY
RC
build() {
  bazel --output_base="$tmp/base" --bazelrc="$tmp/rc" build --config="$arch" \
    --remote_executor=grpc://localhost:8085 "$@" > "$tmp/log" 2>&1
}
# page ID: the page with its headers.
page() {
  curl -sS --max-time 20 --include --aws-sigv4 aws:amz:auto:s3 --user "$RESULTS_ACCESS_KEY_ID:$RESULTS_SECRET_ACCESS_KEY" \
    "http://127.0.0.1:8086/$RESULTS_BUCKET/t/legacy/legacy/$1" > "$tmp/page"
}
# finished ID: waits for the build's last page.
finished() {
  for _ in {1..40}; do
    if page "$1" && grep -qi '^x-amz-meta-grotz-state: finished' "$tmp/page"; then return 0; fi
    sleep 0.5
  done
  fail "no finished page for $1"
}
shows() { grep -qF -- "$1" "$tmp/page" || fail "the page doesn't show: $1"; }

id=5b1c0f5e-6d1f-4c39-9a53-0c1f6c7c9a01
if build --invocation_id=$id //results:fails; then fail "//results:fails was built"; fi
grep -qF "https://results.example/t/legacy/legacy/$id" "$tmp/log" || fail "Bazel didn't print the page's address"
grep -qF -- "$GROTZ_KEY" "$tmp/log" || fail "Bazel didn't print the key, so its absence from the page shows nothing"
finished $id
shows '<h1 class="bad">Failed</h1>'
shows '<h3>//results:fails</h3>'
shows 'the reason it fails'
shows "default-src 'none'"
if grep -qiE "$GROTZ_KEY|made-up-password|<script" "$tmp/page"; then fail "a secret or a script is on the page"; fi
echo "ok: a failed build's page names the target and its error, without the key"

# refused COUNT: the log has said so COUNT times.
refused() {
  for _ in {1..40}; do
    if [[ $(docker logs "$name" 2>&1 | grep -c 'results: .*which stays') -ge $1 ]]; then return 0; fi
    sleep 0.5
  done
  fail "a build with the id of a finished one was not refused ($1)"
}
# The proxy remembers a build for up to 5 s after its end, and refuses the second one itself. After that the
# bucket does.
build --invocation_id=$id //results:works || fail "//results:works failed"
refused 1
sleep 6
# With something to do: Bazel 9.3.3 crashes in a build without changes that has the last build's id.
build --invocation_id=$id --action_env=GROTZ_SALT=later //results:works || fail "//results:works failed"
refused 2
page $id
shows '<h1 class="bad">Failed</h1>'
echo "ok: a finished page stays"

holders=$(docker exec --env SECRET="$RESULTS_SECRET_ACCESS_KEY" "$name" bash -c '
  for process in /proc/[0-9]*; do
    if [[ $process != "/proc/$$" ]] && tr "\0" "\n" < "$process/environ" 2> /dev/null | grep -qF "=$SECRET"; then
      tr "\0" " " < "$process/cmdline"; echo
    fi
  done')
[[ $holders =~ ^[^[:space:]]*proxy\ results\ $ ]] || fail "who has the bucket's key: $holders"
echo "ok: only its own process has the bucket's key"

docker stop --time 5 "$name-s3" > /dev/null
for mode in nowait_for_upload_complete wait_for_upload_complete; do
  start=$SECONDS
  build --bes_upload_mode=$mode --action_env="GROTZ_SALT=$mode" //results:works || fail "a build failed without the bucket ($mode)"
  [[ $((SECONDS - start)) -lt 60 ]] || fail "without the bucket a build took $((SECONDS - start)) s ($mode)"
  if grep -q 'Build Event Protocol upload' "$tmp/log"; then fail "without the bucket Bazel complained ($mode)"; fi
done
echo "ok: builds pass without the bucket"

if curl -fsS -H "x-grotz-key: $GROTZ_KEY" http://localhost:8085/records | grep PublishBuild; then
  fail "a stream of events was taken for a call that stands still"
fi
docker stop --time 120 "$name" > /dev/null
logged '^start: stopped, cache kept' || fail "the machine didn't end in order"
[[ $(docker inspect --format '{{.State.ExitCode}}' "$name") == 0 ]] || fail "the machine ended with an error"
echo "PASSED"
