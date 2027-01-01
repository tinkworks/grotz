#!/bin/bash
# pool.sh with fakes for `fly`, `docker`, `openssl` and `sleep`: nothing leaves this machine. Needs jq.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/config" "$work/apps"

# An app is a directory in $FAKE_APPS with machine, volumes, ips and secrets, as fly's JSON. Every call is
# logged. FAKE_FAIL names one that fails, and FAKE_FAIL_EXEC an executor whose deploy fails.
cat > "$work/bin/fly" <<'FAKE'
#!/bin/bash
set -euo pipefail
echo "$*" >> "$FAKE_LOG"
if [[ -n ${FAKE_FAIL:-} && "$* " == *"$FAKE_FAIL "* ||
  -n ${FAKE_FAIL_EXEC:-} && $* == "deploy --app $FAKE_FAIL_EXEC "* ]]; then
  echo "fly: $* failed" >&2
  exit 1
fi
app=""
args=("$@")
for ((i = 0; i < $#; i++)); do
  case ${args[i]} in
    --app) app=$FAKE_APPS/${args[i + 1]} ;;
    --config) config=${args[i + 1]} ;;
    --image) image=${args[i + 1]} ;;
  esac
done
case "$1 ${2:-}" in
  'apps list') for a in "$FAKE_APPS"/*; do basename "$a"; done | jq -R '{Name: .}' | jq -s . ;;
  'apps create')
    [[ ! -e $FAKE_APPS/$3 ]]
    mkdir "$FAKE_APPS/$3"
    for f in machine volumes ips secrets; do echo '[]' > "$FAKE_APPS/$3/$f"; done ;;
  'apps destroy') rm -r "${FAKE_APPS:?}/$3" ;;
  'machine list') cat "$app/machine" ;;
  'machine start' | 'machine wait') ;;
  'volumes list') cat "$app/volumes" ;;
  'volumes create') echo "[{\"name\":\"$3\",\"size_gb\":40,\"state\":\"created\"}]" > "$app/volumes" ;;
  'ips list') cat "$app/ips" ;;
  'ips allocate-v6')
    jq '. + [{"Type":"private_v6","Address":"fdaa:f::1"}]' "$app/ips" > "$app/new"
    mv "$app/new" "$app/ips" ;;
  'ips release')
    jq --arg a "$3" 'map(select(.Address != $a))' "$app/ips" > "$app/new"
    mv "$app/new" "$app/ips" ;;
  'secrets list') cat "$app/secrets" ;;
  'secrets import') sed 's/^/  stdin: /' >> "$FAKE_LOG" ;;
  'secrets unset') echo '[{"Name":"GROTZ_KEY"}]' > "$app/secrets" ;;
  'ssh console') echo "$(printf 'a%.0s' {1..64})  /etc/image-id" ;;
  deploy*)
    if [[ -n ${image:-} ]]; then
      cp "$config" "$app/toml"
      ip=$(jq -r '.[0].private_ip // empty' "$app/machine")
      env=$(sed -nE 's/^  ([A-Z_]+) = (".*")$/"\1": \2/p' "$config" | paste -sd, -)
      echo "[{\"id\":\"e\",\"state\":\"stopped\",\"private_ip\":\"${FAKE_IP:-${ip:-fdaa::$(basename "$app")}}\",
        \"config\":{\"image\":\"$image@sha256:1\",\"env\":{$env}}}]" > "$app/machine"
    else
      echo x >> "$FAKE_APPS/../deploys"
      echo "[{\"id\":\"m\",\"state\":\"stopped\",\"config\":{\"image\":\"registry/main:$(($(wc -l < "$FAKE_APPS/../deploys")))\",\"env\":{}}}]" > "$app/machine"
    fi ;;
  *) echo "the fake fly doesn't know: $*" >&2; exit 1 ;;
esac
FAKE
# No image here by default; with FAKE_DOCKER there is one.
cat > "$work/bin/docker" <<'FAKE'
#!/bin/bash
[[ -n ${FAKE_DOCKER:-} ]] || exit 1
case $1 in
  create) echo container ;;
  cp) echo packages > "$3" ;;
esac
FAKE
# The names of new executors: grotz-exec-new1, grotz-exec-new2, ...
cat > "$work/bin/openssl" <<'FAKE'
#!/bin/bash
echo x >> "$FAKE_APPS/../names"
echo "new$(($(wc -l < "$FAKE_APPS/../names")))"
FAKE
printf '#!/bin/bash\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH" FAKE_LOG="$work/log" FAKE_APPS="$work/apps" GROTZ_CONFIG_DIR="$work/config"
unset FLY GROTZ_MAX_EXECUTORS GROTZ_DEPLOY_NOW GROTZ_FLY_ORG

fail() {
  echo "test/pool.sh: $*" >&2
  echo "--- log" >&2
  cat "$work/log" >&2 || true
  echo "--- said" >&2
  cat "$work/err" >&2 || true
  exit 1
}
calls() { grep -c -- "$1" "$work/log" || true; }
pool() {
  : > "$work/log"
  "$here/pool.sh" "$@" > "$work/out" 2> "$work/err"
}
# changed: whether anything but reading was asked of fly.
changed() { grep -qvE '^(apps|machine|volumes|ips|secrets) list' "$work/log"; }
# printed TEXT: a dry run printed it.
printed() { grep -qF -- "$1" "$work/out" || fail "a dry run doesn't print \"$1\": $(cat "$work/out")"; }
in_state() { grep -qx -- "$1" "$work/config/pool" || fail "the state lacks: $1"; }
quiet() { ! grep -q -e SECRETKEY -e grotz-main -e grotz-exec "$work/err" || fail "a message shows a name or the key"; }
# app NAME ROLE VOLUME GB: an app that is there already.
app() {
  mkdir "$work/apps/$1"
  echo "[{\"id\":\"$1\",\"state\":\"stopped\",\"private_ip\":\"fdaa::$1\",\"config\":{\"image\":\"registry/old:1\",\"env\":{\"ROLE\":\"$2\"}}}]" > "$work/apps/$1/machine"
  echo "[{\"name\":\"$3\",\"size_gb\":$4,\"state\":\"created\"},{\"name\":\"gone\",\"size_gb\":1,\"state\":\"pending_destroy\"}]" > "$work/apps/$1/volumes"
  echo '[{"Type":"shared_v4","Address":"66.0.0.1"},{"Type":"v6","Address":"2a09::1"}]' > "$work/apps/$1/ips"
  echo '[{"Name":"GROTZ_KEY"},{"Name":"DATABASE_URL"},{"Name":"EXECUTORS"}]' > "$work/apps/$1/secrets"
}

printf grotz-main > "$work/config/app"
printf SECRETKEY > "$work/config/key"
app grotz-main '' data 200
echo '[{"id":"m","state":"stopped","config":{"image":"registry/main:0","env":{}}}]' > "$work/apps/grotz-main/machine"

# 1. A dry run reads, prints, and changes nothing.
pool --dry-run count 2 || fail "a dry run failed"
! changed || fail "a dry run changed something"
[[ ! -e $work/config/pool ]] || fail "a dry run wrote the state"
printed 'fly apps create grotz-exec-new1'
printed 'fly volumes create executor_data'
! grep -q SECRETKEY "$work/out" "$work/log" || fail "a dry run shows the key"
rm "$work/names"

# 2. Two new executors: own apps, 40 GB, a private address only, the main image, and the link to them.
pool count 2 || fail "count 2 failed"
in_state executors=grotz-exec-new1,grotz-exec-new2
[[ $(calls '^volumes create executor_data .*--size 40') == 2 ]] || fail "not two volumes of 40 GB"
[[ $(calls '^deploy --app grotz-exec-new.*--image registry/main:0') == 2 ]] || fail "not both on the main image"
grep -qx '  CACHE_BYTES = "32212254720"' "$work/apps/grotz-exec-new1/toml" || fail "the cache of a 40 GB volume isn't 30 GB"
grep -qx '  MAIN_HOST = "grotz-main.internal"' "$work/apps/grotz-exec-new1/toml" || fail "not the main app's name"
grep -qx '  stdin: PRIVATE_ALLOW=fdaa::grotz-exec-new1,fdaa::grotz-exec-new2' "$work/log" || fail "the link doesn't let them in"
grep -qx '  stdin: EXECUTORS=grotz-exec-new1.flycast,grotz-exec-new2.flycast' "$work/log" || fail "main doesn't know them"
[[ $(stat -c %a "$work/config/pool" 2> /dev/null || stat -f %Lp "$work/config/pool") == 600 ]] || fail "the state is not mode 600"
[[ $(grep -v '^  stdin' "$work/log") != *SECRETKEY* ]] || fail "the key is an argument"
quiet
# Again: nothing to do, so nothing restarts.
pool count 2 || fail "count 2 again failed"
! grep -E '^(deploy|secrets import|apps create)' "$work/log" || fail "the second count changed something"

# A new key goes to every executor, once.
printf SECRETKEY2 > "$work/config/key"
pool count 2 || fail "count 2 with a new key failed"
[[ $(calls 'stdin: GROTZ_KEY=SECRETKEY2') == 2 && $(calls '^deploy --app grotz-exec') == 2 ]] || fail "a new key didn't reach both"
pool count 2 || fail "count 2 after a new key failed"
[[ $(calls '^deploy') == 0 ]] || fail "a key that had arrived was sent again"

# 3. The cap, and removing only with --yes.
if pool count 5; then fail "more than 4 executors"; fi
if GROTZ_MAX_EXECUTORS=2 pool count 3; then fail "more than GROTZ_MAX_EXECUTORS"; fi
if pool count 1; then fail "removed a volume without --yes"; fi
# An executor at work is waited for: nothing is destroyed while the wait fails.
if FAKE_FAIL='machine list --app grotz-exec-new2 --json' pool count 1 --yes; then fail "removed one without a look at it"; fi
[[ $(calls '^apps destroy') == 0 ]] || fail "destroyed an executor that may be at work"
# An app this fly can't see isn't gone.
mv "$work/apps/grotz-exec-new2" "$work/hidden"
if pool count 1; then fail "forgot an app it can't see"; fi
mv "$work/hidden" "$work/apps/grotz-exec-new2"
mv "$work/apps/grotz-main" "$work/hidden"
if pool count 1 --yes; then fail "went ahead in another account"; fi
mv "$work/hidden" "$work/apps/grotz-main"
in_state executors=grotz-exec-new1,grotz-exec-new2
if pool count 1; then fail "removed a volume without --yes"; fi
! changed || fail "count without --yes changed something"
grep -q 'volume of 40 GB.*--yes' "$work/err" || fail "doesn't say what would go"
if FAKE_FAIL='secrets import --app grotz-main' pool count 1 --yes; then fail "a link that could not be set exited 0"; fi
in_state executors=grotz-exec-new1
in_state link=
pool count 1 || fail "count after a failed link failed"
[[ $(calls '^apps destroy') == 0 && $(calls '^secrets import --app grotz-main') == 1 ]] || fail "did not just set the link"

# 4. An app that was made before a failure is finished by the next run, not made twice.
if FAKE_FAIL='volumes create executor_data --app grotz-exec-new3 --region iad --size 40 --yes' pool count 2; then fail "a failed volume exited 0"; fi
grep -q 'run the same command again' "$work/err" || fail "doesn't say how to finish"
quiet
in_state executors=grotz-exec-new1,grotz-exec-new3
pool count 2 || fail "the second try failed"
[[ $(calls '^apps create') == 0 && $(calls '^volumes create') == 1 && $(calls '^deploy') == 1 ]] || fail "did more or less than what was left"

# 5. deploy: main first, after waiting, then every executor on the new image; the link stays as it is.
pool deploy || fail "deploy failed"
[[ $(grep -nE '^(machine list --app grotz-main|deploy )' "$work/log" | cut -d' ' -f1-4 | head -2 | tail -1) == *'deploy --local-only'* ]] || fail "main was not deployed first, after a look at it"
[[ $(calls '^deploy --app grotz-exec.*--image registry/main:1') == 2 ]] || fail "not every executor on the new image"
[[ $(calls '^secrets import --app grotz-main') == 0 ]] || fail "an unchanged link was set again"
if FAKE_FAIL='deploy --local-only --ha=false --app grotz-main --config '"$here/fly.toml --yes $here" pool deploy; then fail "a failed deploy exited 0"; fi
[[ $(calls 'grotz-exec') == 0 ]] || fail "the executors were touched after a failed deploy"
# One that fails is said out loud, and finishing doesn't deploy main or the first again.
if FAKE_FAIL_EXEC=grotz-exec-new3 pool deploy; then fail "a failed executor exited 0"; fi
grep -q 'the main app was deployed, but.*count 2' "$work/err" || fail "doesn't say how to finish"
quiet
pool count 2 || fail "finishing failed"
[[ $(calls '^deploy') == 1 && $(calls '^deploy --app grotz-exec-new3') == 1 ]] || fail "finishing deployed more than what was left"

# 6. adopt-executor: its volume stays, whatever its name and size.
app simee-exec executor old_cache 100
app simee '' simee_data 400
if pool adopt-executor simee; then fail "took a main machine for an executor"; fi
if pool adopt-executor grotz-main; then fail "adopted the main app"; fi
if pool adopt-executor nobody; then fail "adopted an app that isn't there"; fi
pool adopt-executor simee-exec || fail "adopt-executor failed"
[[ $(calls '^volumes create') == 0 && $(calls '^apps create') == 0 && $(calls '^apps destroy') == 0 ]] || fail "made or removed something"
grep -qx '  source = "old_cache"' "$work/apps/simee-exec/toml" || fail "not on its own volume"
grep -qx "  CACHE_BYTES = \"$((81 * (1 << 30)))\"" "$work/apps/simee-exec/toml" || fail "the cache of 100 GB isn't 81 GB"
grep -qx '  DROP_MAIN_DATA = ""' "$work/apps/simee-exec/toml" || fail "an executor would delete a main machine's data"
in_state executors=grotz-exec-new1,grotz-exec-new3,simee-exec

# 7. adopt-main: only with --yes; resumed after a failure; sizes read from the volume; only a grotz.
if pool adopt-main simee --yes; then fail "adopted an app that isn't a grotz"; fi
! changed || fail "changed an app that isn't a grotz"
jq '.[0].config.env = {"IDLE_MINUTES":"10"}' "$work/apps/simee/machine" > "$work/new"
mv "$work/new" "$work/apps/simee/machine"
if pool adopt-main simee; then fail "adopt-main without --yes"; fi
! changed || fail "adopt-main without --yes changed something"
grep -q '400 GB' "$work/err" || fail "doesn't name the volume's size"
if pool adopt-main simee-exec --yes; then fail "adopt-main took an executor"; fi
pool --dry-run adopt-main simee --yes || fail "a dry run of adopt-main failed"
! changed || fail "a dry run of adopt-main changed something"
printed 'fly ips release 66.0.0.1'
printed 'volume simee_data, 400 GB: a cache of 336 GB; its first start deletes'
if FAKE_FAIL_EXEC=simee pool adopt-main simee --yes; then fail "a failed adoption exited 0"; fi
in_state main_before=simee
pool adopt-main simee --yes || fail "the second try of adopt-main failed"
grep -qx '  source = "simee_data"' "$work/apps/simee/toml" || fail "not on its own volume"
grep -qx "  CACHE_BYTES = \"$((336 * (1 << 30)))\"" "$work/apps/simee/toml" || fail "the cache of 400 GB isn't 336 GB"
grep -qx '  DROP_MAIN_DATA = "yes"' "$work/apps/simee/toml" || fail "the old data would stop its start"
[[ $(jq -r 'map(.Type) | join(",")' "$work/apps/simee/ips") == private_v6 ]] || fail "a public address is left"
[[ $(cat "$work/apps/simee/secrets") != *DATABASE_URL* ]] || fail "it still has the database"
grep -q 'stdin: EXECUTORS=.*,simee.flycast' "$work/log" || fail "main doesn't know it"
app late executor executor_data 40
if pool adopt-executor late; then fail "a fifth executor"; fi
if pool count 3; then fail "removed 400 GB without --yes"; fi
pool status || fail "status failed"
! changed || fail "status changed something"
grep -q "^4 simee: stopped, main's image, volume simee_data 400 GB, 0 public" "$work/out" || fail "status: $(cat "$work/out")"

# 8. In deploy.yml: no files, no key, no names, and the link left alone.
echo '[{"id":"m","state":"stopped","config":{"image":"registry/main:9","env":{}}}]' > "$work/apps/grotz-main/machine"
ci() { GROTZ_CONFIG_DIR=$work/none FAKE_DOCKER=yes FLY_APP=grotz-main FLY_EXECUTORS=$1 pool deploy-executors; }
ci 'grotz-exec-new1, simee' || fail "deploy-executors failed"
[[ $(calls '^deploy .*--image registry/main:9') == 2 && $(calls '^secrets') == 0 && $(calls '^ssh') == 0 ]] || fail "not just the two deploys"
grep -qx '  DROP_MAIN_DATA = "yes"' "$work/apps/simee/toml" || fail "an adopted app forgot what it was"
! grep -q -e simee -e grotz- "$work/out" "$work/err" || fail "the public log shows a name"
if FAKE_FAIL_EXEC=simee-exec ci simee-exec; then fail "a failed executor exited 0"; fi
! grep -q -e simee -e grotz- "$work/out" "$work/err" || fail "the public log shows a name after a failure"
if FAKE_IP=fdaa::other ci simee-exec; then fail "a new address, which main doesn't let in, exited 0"; fi

# 9. Nobody left: the link closes.
pool count 0 --yes || fail "count 0 failed"
in_state executors=
in_state main_before=
grep -qx '  stdin: PRIVATE_PORTS=' "$work/log" || fail "the link is still open"
echo "test/pool.sh: ok"
