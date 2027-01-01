#!/bin/bash
# tenant.sh, with a fake `fly`: nothing leaves this machine. Needs jq and openssl.
#
#   test/tenant.sh                          tenant.sh
#   GROTZ=target/ci/grotz test/tenant.sh    `grotz tenant` instead, for the parts about tenants of the pool
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tool=("$here/tenant.sh")
if [[ -n ${GROTZ:-} ]]; then
  [[ -x $GROTZ && ! -d $GROTZ ]] || { echo "test/tenant.sh: no program at $GROTZ" >&2; exit 1; }
  tool=("$GROTZ" tenant)
fi
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/tenants"

# Every call is logged. It knows the names of the app's secrets, as Fly does. FAKE_FAIL names a subcommand that fails, such as "deploy --app grotz-main".
cat > "$work/bin/fly" <<'FAKE'
#!/bin/bash
echo "$*" >> "$FAKE_LOG"
if [[ -n ${FAKE_FAIL:-} && $* == *"$FAKE_FAIL"* ]]; then
  echo "fly: $FAKE_FAIL failed (grotz-main)" >&2
  exit 1
fi
case $1 in
  secrets)
    case $2 in
      import)
        lines=$(cat)
        printf '%s\n' "$lines" >> "$FAKE_LOG.stdin"
        printf '%s\n' "$lines" | sed 's/=.*//' >> "$FAKE_LOG.names" ;;
      unset)
        for name in "$@"; do
          sed "/^$name\$/d" "$FAKE_LOG.names" > "$FAKE_LOG.kept"
          mv "$FAKE_LOG.kept" "$FAKE_LOG.names"
        done ;;
      list)
        names=$(sort -u "$FAKE_LOG.names" 2> /dev/null; printf '%s\n' "${FAKE_SECRETS:-}")
        if [[ $* == *--json ]]; then
          printf '%s\n' "$names" | jq -R 'split(" ")[0] // empty | {name: ., digest: "abc"}' | jq -s .
        else printf '%s\n' "$names"; fi ;;
    esac ;;
  machine)
    case $2 in
      list)
        if [[ $* == *grotz-exec-* ]]; then echo '[{"id":"e1","private_ip":"fdaa::9"}]'
        else echo '[{"id":"m1","state":"'"${FAKE_STATE:-stopped}"'","config":{"image":"registry.fly.io/main:new"}}]'; fi ;;
    esac ;;
  ssh) echo "$(printf 'a%.0s' {1..64})  /etc/image-id" ;;
esac
FAKE
# The real openssl, with its arguments written down: no key or root may be one of them.
# shellcheck disable=SC2016
printf '#!/bin/bash\necho "$*" >> "$FAKE_LOG.argv"\nexec %q "$@"\n' "$(command -v openssl)" > "$work/bin/openssl"
printf '#!/bin/bash\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH" FAKE_LOG="$work/log" GROTZ_TENANT_DIR="$work/tenants"
export GROTZ_APP_FILE="$work/config/app" GROTZ_ROOT_FILE="$work/config/root" GROTZ_REVOKED_FILE="$work/config/revoked"
export GROTZ_LOOK_SECONDS=0 # the tool's own `sleep`
unset GROTZ_DEPLOY_NOW GROTZ_FLY_ORG GROTZ_MAX_EXECUTORS FLY

fail() {
  echo "test/tenant.sh: $*" >&2
  echo "--- log" >&2
  cat "$work/log" >&2 || true
  exit 1
}
count() { grep -c -- "$1" "$work/log" || true; }
# openssl_hmac KEY MESSAGE
openssl_hmac() { printf '%s' "$2" | openssl dgst -sha256 -hmac "$1" | sed 's/^.*= *//'; }
tenant() { "${tool[@]}" "$@" 2> "$work/err"; }

# Tenants with their own app, and the HMAC in bash: only tenant.sh has these.
if [[ -z ${GROTZ:-} ]]; then
printf 'app=grotz-main\nkey=SECRETKEY\nexecutors=grotz-exec-one,grotz-exec-two\n' > "$work/tenants/acme"
printf 'app=grotz-solo\nkey=SECRETKEY\nexecutors=\n' > "$work/tenants/solo"

# 1. A deploy gives the executors the new image, with the count that was kept.
: > "$work/log"
tenant deploy acme || fail "deploy failed: $(cat "$work/err")"
[[ $(count '^deploy .*--app grotz-main') == 1 ]] || fail "the tenant was not deployed once"
[[ $(count '^deploy .*--app grotz-exec-.*--image registry.fly.io/main:new') == 2 ]] || fail "both executors were not deployed on the new image"
first=$(grep -n '^deploy .*--app grotz-main' "$work/log" | head -1 | cut -d: -f1)
last=$(grep -n '^deploy .*--app grotz-exec' "$work/log" | head -1 | cut -d: -f1)
((first < last)) || fail "the executors were deployed before the tenant"
[[ $(count '^apps create') == 0 && $(count '^apps destroy') == 0 ]] || fail "the count of executors changed"
[[ $(grep -c 'executors=' "$work/tenants/acme") == 1 && $(cat "$work/tenants/acme") == *grotz-exec-one,grotz-exec-two* ]] || fail "the state file changed"

[[ $(count '^secrets import --app grotz-main') == 1 ]] || fail "the private link was not set"

# 2. Again: the same calls, but for the private link, which hasn't changed. Setting it restarts the machine.
grep -v '^secrets import' "$work/log" > "$work/log1"
: > "$work/log"
tenant deploy acme || fail "the second deploy failed"
diff -q <(sed "s|--config [^ ]*||" "$work/log") <(sed "s|--config [^ ]*||" "$work/log1") > /dev/null || fail "the second deploy did something else"
# It is set again when it changed, when it could not be set the last time, and by \`executors\`.
sed -i.bak 's/fdaa::9/fdaa::8/' "$work/bin/fly"
: > "$work/log"
if FAKE_FAIL='secrets import' tenant deploy acme; then fail "a link that could not be set exited 0"; fi
[[ $(count '^secrets import') == 1 ]] || fail "a changed link was not set"
: > "$work/log"
tenant deploy acme || fail "the deploy after a failed link failed"
[[ $(count '^secrets import') == 1 ]] || fail "a link that could not be set was not set again"
: > "$work/log"
tenant executors acme 2 || fail "executors failed"
[[ $(count '^secrets import') == 1 ]] || fail "\`executors\` did not set the link"

# 3. A deploy that fails leaves the executors alone.
: > "$work/log"
if FAKE_FAIL='deploy --local-only' tenant deploy acme; then fail "a failed deploy exited 0"; fi
[[ $(count 'grotz-exec') == 0 ]] || fail "the executors were touched after a failed deploy"
[[ $(cat "$work/err") != *'are not on the new image'* ]] || fail "said the tenant was deployed when it was not"

# 4. Executors that fail are said out loud, with the way to finish, and no name or key.
: > "$work/log"
if FAKE_FAIL='deploy --app grotz-exec-two' tenant deploy acme; then fail "a failed executor deploy exited 0"; fi
grep -q 'acme was deployed, but its 2 executor(s) are not on the new image.*executors acme 2' "$work/err" \
  || fail "no message about the executors: $(cat "$work/err")"
! grep -q -e SECRETKEY -e grotz-main "$work/err" || fail "the message shows a name or the key"

# 5. No executors: only the deploy.
: > "$work/log"
tenant deploy solo || fail "deploy of a tenant without executors failed"
(($(wc -l < "$work/log") == 2)) || fail "more than the wait and the deploy ran"
[[ $(count '^deploy') == 1 && $(count '^machine list --app grotz-solo') == 1 ]] || fail "not one wait and one deploy"

# 6. An unknown tenant.
if tenant deploy nobody; then fail "an unknown tenant exited 0"; fi
grep -q 'no tenant named nobody' "$work/err" || fail "no message for an unknown tenant"
# 7. Fewer executors, also with macOS's bash.
: > "$work/log"
tenant executors acme 0 || fail "executors 0 failed: $(cat "$work/err")"
[[ $(count '^apps destroy grotz-exec') == 2 ]] || fail "the executors were not destroyed"

# 8. HMAC-SHA256 as made here: RFC 4231's test cases 1, 2 and 6 (a key longer than a block), then
# openssl's own with keys made up here.
hmac() { (source "$here/tenant.sh" && hmac_sha256 "$1" "$2"); }
[[ $(hmac "$(printf '\x0b%.0s' {1..20})" 'Hi There') == b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7 ]] || fail "RFC 4231 case 1"
[[ $(hmac Jefe 'what do ya want for nothing?') == 5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843 ]] || fail "RFC 4231 case 2"
[[ $(hmac "$(printf '\xaa%.0s' {1..131})" 'Test Using Larger Than Block-Size Key - Hash Key First') \
  == 60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54 ]] || fail "RFC 4231 case 6"
for key in throwaway-key-of-32-characters!! "$(printf 'k%.0s' {1..64})" "$(printf 'L~"%.0s' {1..40})"; do
  [[ $(hmac "$key" grotz-key/v1/a/b) == "$(openssl_hmac "$key" grotz-key/v1/a/b)" ]] || fail "not openssl's HMAC"
done
fi

# 9. The pool. `create` makes nothing.
: > "$work/log"
for args in 'create acme' 'create o/repo' create; do
  # shellcheck disable=SC2086
  if tenant $args; then fail "\`$args\` exited 0"; fi
  grep -q 'add owner/repo' "$work/err" || fail "\`$args\` did not point to add"
done
[[ ! -s $work/log ]] || fail "create called fly"

mkdir -p "$work/config"
echo grotz-pool > "$work/config/app"
if tenant add o/repo; then fail "add without a root exited 0"; fi
[[ ! -e $work/config/revoked ]] || fail "add without a root wrote the list"

# A root that the app has and this machine doesn't is not replaced.
if FAKE_SECRETS='GROTZ_ROOT  abc' tenant init-root; then fail "init-root replaced the app's root"; fi
[[ ! -e $work/config/root && $(count '^secrets import') == 0 ]] || fail "init-root made or set a root"
: > "$work/log.stdin"
: > "$work/log.argv"
out=$(tenant init-root) || fail "init-root failed: $(cat "$work/err")"
secret=$(cat "$work/config/root")
[[ ${#secret} == 64 && $(ls -l "$work/config/root") == -rw-------* ]] || fail "the root is not 64 characters, mode 600"
[[ $(cat "$work/log.stdin") == "GROTZ_ROOT=$secret" ]] || fail "GROTZ_ROOT was not set through stdin"
[[ $out != *"$secret"* && $(cat "$work/err") != *"$secret"* ]] || fail "init-root printed the root"
grep -q 'restarts the machine' "$work/err" || fail "did not say that it waits"
: > "$work/log.stdin"
tenant init-root > /dev/null || fail "init-root again failed"
[[ $(cat "$work/config/root") == "$secret" && $(cat "$work/log.stdin") == "GROTZ_ROOT=$secret" ]] || fail "the root changed"
chmod 644 "$work/config/root"
if tenant add o/repo; then fail "a root that others can read was used"; fi
chmod 600 "$work/config/root"

# key_of TENANT[#N]: what openssl says it is. The test may pass the root as an argument; tenant.sh may not.
key_of() { openssl_hmac "$secret" "grotz-key/v1/$1"; }
# has TEXT KEY TENANT
has() {
  [[ $1 == *"key: $2"* && $1 == *'build:fly --remote_executor=grpcs://grotz-pool.fly.dev'* \
    && $1 == *"build:fly --remote_header=x-grotz-tenant=$3"$'\n'* && $1 == *"build:fly --remote_header=x-grotz-key=$2"* ]]
}
: > "$work/log"
: > "$work/log.argv"
out=$(tenant add o/repo) || fail "add failed: $(cat "$work/err")"
cp "$work/log.argv" "$work/argv.add"
has "$out" "$(key_of o/repo)" o/repo || fail "add did not print generation 0: $out"
# The first one only looks whether the app has a list that is missing here.
[[ $(cat "$work/log") == "secrets list --app grotz-pool${GROTZ:+ --json}" ]] || fail "adding a new tenant touched the app"
[[ $(tenant show o/repo) == "$out" && $(tenant add o/repo) == "$out" ]] || fail "show and add again differ"
[[ $(ls -l "$work/config/revoked") == -rw-------* ]] || fail "the list is not mode 600"
tenant add Other/x.y_z > /dev/null || fail "add of a second tenant failed"

# secret_is VALUE: GROTZ_REVOKED was set once, to VALUE.
# `grotz` sets a marker in the same call, and then it is the only one on the app.
secret_is() {
  [[ $(head -1 "$work/log.stdin") == "GROTZ_REVOKED=$1" && $(count '^secrets import --app grotz-pool') == 1 ]] || return 1
  if [[ -z ${GROTZ:-} ]]; then
    [[ $(wc -l < "$work/log.stdin") -eq 1 ]]
  else
    [[ $(wc -l < "$work/log.stdin") -eq 2 && $(tail -1 "$work/log.stdin") =~ ^GROTZ_LIST_[0-9]+_[0-9a-f]+=1$ \
      && $(grep '^GROTZ_LIST_' "$work/log.names") == "$(tail -1 "$work/log.stdin" | sed 's/=.*//')" ]]
  fi
}
fresh() { : > "$work/log" && : > "$work/log.stdin"; }
# untouched: nothing was changed on the app. It may have been asked at the names of its secrets.
untouched() { [[ -z $(grep -v "^secrets list --app grotz-pool${GROTZ:+ --json}$" "$work/log" || true) ]]; }

fresh
out=$(tenant rotate-key o/repo) || fail "rotate-key failed: $(cat "$work/err")"
has "$out" "$(key_of 'o/repo#1')" o/repo || fail "rotate-key did not print generation 1"
secret_is o/repo=1 || fail "rotate-key set $(cat "$work/log.stdin")"
grep -q '^machine list --app grotz-pool' "$work/log" || fail "did not wait for idle"
[[ $(tenant show o/repo) == "$out" ]] || fail "show after rotate-key"

fresh
if tenant remove o/repo; then fail "remove without --yes exited 0"; fi
[[ ! -s $work/log ]] || fail "remove without --yes did something"
out=$(tenant remove o/repo --yes) || fail "remove failed"
secret_is o/repo || fail "remove set $(cat "$work/log.stdin")"
[[ $out != *"$(key_of 'o/repo#1')"* ]] || fail "remove printed a key"
[[ $(tenant show o/repo) == 'o/repo: revoked' ]] || fail "show of a revoked tenant"
fresh
tenant remove o/repo --yes > /dev/null || fail "remove again failed"
if tenant rotate-key o/repo; then fail "a revoked tenant's key was rotated"; fi
untouched || fail "nothing changed, but the app was touched"
[[ $(tenant list) == $'Other/x.y_z live\no/repo revoked' ]] || fail "list: $(tenant list)"

# Added again, it gets the next generation, never the revoked key's. The secret holds the whole list.
fresh
out=$(tenant add o/repo) || fail "add of a revoked tenant failed"
has "$out" "$(key_of 'o/repo#2')" o/repo || fail "add after remove did not print generation 2"
secret_is o/repo=2 || fail "add set $(cat "$work/log.stdin")"
fresh
tenant remove Other/x.y_z --yes > /dev/null || fail "remove of the second tenant failed"
secret_is Other/x.y_z,o/repo=2 || fail "not the whole list: $(cat "$work/log.stdin")"

# 10. A change that could not be set is said, and the same command finishes it.
fresh
if out=$(FAKE_FAIL='secrets import' tenant rotate-key o/repo); then fail "a failed rotate-key exited 0"; fi
[[ -z $out ]] || fail "printed a key that does not work: $out"
grep -q "NOT live.*old key still works.*rotate-key o/repo' again" "$work/err" || fail "no way to finish: $(cat "$work/err")"
! grep -q -e grotz-pool -e "$secret" "$work/err" || fail "the message shows the app or the root"
[[ $(tenant list) == *'o/repo live (not live yet)'* ]] || fail "list does not say it is not live"
fresh
out=$(tenant rotate-key o/repo) || fail "the second rotate-key failed"
has "$out" "$(key_of 'o/repo#3')" o/repo || fail "finishing made another generation"
secret_is Other/x.y_z,o/repo=3 || fail "finishing set $(cat "$work/log.stdin")"
[[ $(tenant list) != *'not live'* ]] || fail "still not live"

# Never idle: nothing is set. GROTZ_DEPLOY_NOW=1 doesn't wait.
fresh
if FAKE_STATE=started tenant remove o/repo --yes > /dev/null; then fail "a busy machine was restarted"; fi
[[ $(count '^secrets import') == 0 ]] || fail "set the secret while busy"
grep -q "NOT live.*remove o/repo --yes' again" "$work/err" || fail "no way to finish a remove"
fresh
FAKE_STATE=started GROTZ_DEPLOY_NOW=1 tenant remove o/repo --yes > /dev/null || fail "GROTZ_DEPLOY_NOW did not deploy"
secret_is Other/x.y_z,o/repo || fail "the finished remove set $(cat "$work/log.stdin")"
fresh
if FAKE_FAIL='secrets import' tenant add o/repo > /dev/null; then fail "a failed add exited 0"; fi
grep -q "add o/repo' again" "$work/err" || fail "no way to finish an add"
out=$(tenant add o/repo) || fail "the second add failed"
has "$out" "$(key_of 'o/repo#4')" o/repo || fail "finishing an add made another generation"

# A list that can't be read whole sets nothing.
# Without the list, but with GROTZ_REVOKED on the app, a change would forget who was revoked.
mv "$work/config/revoked" "$work/revoked.good"
: > "$work/log"
for args in 'add new/two' 'rotate-key o/repo' 'remove o/repo --yes'; do
  # shellcheck disable=SC2086 # the arguments
  if FAKE_SECRETS='GROTZ_REVOKED  abc' tenant $args; then fail "$args went ahead without the list"; fi
  # shellcheck disable=SC2086
  if FAKE_FAIL='secrets list' tenant $args; then fail "$args went ahead without knowing of a list"; fi
done
[[ ! -e $work/config/revoked && $(count '^secrets import') == 0 ]] || fail "a change without the list did something"
mv "$work/revoked.good" "$work/config/revoked"
# With the list too, nothing is changed when the app can't be asked whether it is the newest.
if FAKE_FAIL='secrets list' tenant rotate-key o/repo; then fail "went ahead without knowing whether the list is the newest"; fi
[[ $(count '^secrets import') == 0 && $(tenant list) != *'not live'* ]] || fail "a change that was refused did something"

cp "$work/config/revoked" "$work/revoked.good"
echo 'broken' >> "$work/config/revoked"
fresh
if tenant rotate-key o/repo > /dev/null; then fail "a broken list was used"; fi
[[ ! -s $work/log ]] || fail "a broken list reached the app"
cp "$work/revoked.good" "$work/config/revoked"

# 11. No key or root was an argument of openssl or fly. (The test's own -hmac calls come after argv.add.)
! grep -q -e "$secret" "$work/argv.add" || fail "the root was in openssl's arguments"
[[ -n ${GROTZ:-} || -s $work/argv.add ]] || fail "openssl's arguments were not recorded"
: > "$work/log.argv"
tenant rotate-key o/repo > /dev/null
! grep -q -e "$secret" "$work/log.argv" "$work/log" || fail "the root was in an argument"

# 12. --dry-run changes nothing and shows no key, root or app name.
cp "$work/config/revoked" "$work/revoked.good"
for args in init-root 'add o/repo' 'add new/one' 'rotate-key o/repo' 'remove o/repo --yes' 'show o/repo' 'show new/one'; do
  fresh
  # shellcheck disable=SC2086
  out=$(tenant --dry-run $args) || fail "--dry-run $args failed: $(cat "$work/err")"
  [[ ! -s $work/log ]] || fail "--dry-run $args called fly"
  diff -q "$work/config/revoked" "$work/revoked.good" > /dev/null || fail "--dry-run $args changed the list"
  ! grep -q -E -e "$secret|grotz-pool|[0-9a-f]{64}" <<< "$out$(cat "$work/err")" || fail "--dry-run $args shows a secret: $out"
done
out=$(tenant --dry-run rotate-key o/repo)
# `grotz` sets a marker too.
# shellcheck disable=SC2001 # the number is a pattern
[[ -z ${GROTZ:-} ]] || out=$(sed 's/GROTZ_LIST_[0-9]*_<random>=1\\n//' <<< "$out")
[[ $out == *"printf 'GROTZ_REVOKED=%s\n' '<redacted>' | fly secrets import"* ]] || fail "--dry-run shows no command"
out=$(GROTZ_ROOT_FILE="$work/none" tenant --dry-run init-root) || fail "--dry-run init-root without a root failed"
[[ $out == *'openssl rand'* && ! -e $work/none ]] || fail "--dry-run init-root made a root"

# 13. The two kinds of tenant are told apart, and the pool's app is not destroyed.
fresh
for args in 'destroy o/repo --yes' 'executors o/repo 1' 'deploy o/repo' 'add acme' 'remove acme --yes' 'add a/b/c' 'add ../é'; do
  # shellcheck disable=SC2086
  if tenant $args > /dev/null; then fail "\`$args\` exited 0"; fi
done
printf 'app=grotz-pool\nkey=SECRETKEY\nexecutors=\n' > "$work/tenants/main"
if tenant destroy main --yes; then fail "the pool's app was destroyed"; fi
[[ ! -s $work/log ]] || fail "a refused command called fly"
# old_list_refused: tenant.sh changes nothing with a list from before `grotz tenant` changed the app.
old_list_refused() {
  printf 'a/b 0 live\nz/z 0 live\n' > "$work/config/revoked"
  fresh
  for args in 'add new/two' 'rotate-key z/z' 'remove z/z --yes'; do
    # shellcheck disable=SC2086
    if "$here/tenant.sh" $args > /dev/null 2> "$work/err"; then fail "tenant.sh $args set an older list"; fi
    grep -q "kept by 'grotz tenant' now" "$work/err" || fail "tenant.sh did not point to grotz: $(cat "$work/err")"
  done
  [[ $(grep -cv '^secrets list ' "$work/log") == 0 && $(cat "$work/config/revoked") == $'a/b 0 live\nz/z 0 live' ]] \
    || fail "tenant.sh changed something with an older list"
}
if [[ -n ${GROTZ:-} ]]; then
  # 14. An older copy of the list is refused, whatever the change, and the newest isn't. tenant.sh refuses both.
  tenant remove new/one --yes > /dev/null || fail "remove failed"
  cp "$work/config/revoked" "$work/revoked.newest"
  cp "$work/revoked.good" "$work/config/revoked"
  fresh
  for args in 'add new/one' 'add o/other' 'rotate-key o/repo' 'remove o/repo --yes'; do
    # shellcheck disable=SC2086
    if tenant $args > /dev/null; then fail "$args went ahead with an older copy"; fi
    grep -q "older copy.*marker $(grep '^GROTZ_LIST_' "$work/log.names")" "$work/err" || fail "did not say which copy is newer: $(cat "$work/err")"
  done
  untouched || fail "an older copy reached the app"
  diff -q "$work/config/revoked" "$work/revoked.good" > /dev/null || fail "an older copy was changed"
  cp "$work/revoked.newest" "$work/config/revoked"
  if "$here/tenant.sh" list 2> "$work/err"; then fail "tenant.sh took a list with markers"; fi
  grep -q 'grotz tenant' "$work/err" || fail "tenant.sh did not point to grotz"
  tenant rotate-key o/repo > /dev/null || fail "the newest copy was refused: $(cat "$work/err")"
  # One laptop removes a tenant with grotz, and another has tenant.sh and a list from before.
  tenant add a/b > /dev/null || fail "add failed: $(cat "$work/err")"
  tenant remove a/b --yes > /dev/null || fail "remove failed: $(cat "$work/err")"
  cp "$work/config/revoked" "$work/revoked.newest"
  old_list_refused

  # 15. Two machines changed tenants. The older file has a removal of its own that isn't on the app. What the message
  # says keeps both removals.
  sed 's/^a\/b .*/a\/b 0 live/; s/^marker .*/marker GROTZ_LIST_1_aa/' "$work/revoked.newest" > "$work/config/revoked"
  echo 'c/d 0 revoked remove' >> "$work/config/revoked"
  if tenant remove c/d --yes > /dev/null; then fail "one of two files was taken"; fi
  grep -q 'Keep both' "$work/err" || fail "no way to merge: $(cat "$work/err")"
  cat "$work/config/revoked" "$work/revoked.newest" | awk '
    $1 == "marker" { if (!seen[$2]++) print "marker", $2, "next"; next }
    { if ($2 > n[$1]) n[$1] = $2; n[$1] += 0; if ($3 == "revoked") r[$1] = 1 }
    END { for (t in n) print t, n[t], (r[t] ? "revoked" : "live") }' > "$work/merged"
  cp "$work/merged" "$work/config/revoked"
  fresh
  # Already so in the file, but not on the app: it must be set all the same.
  tenant remove a/b --yes > /dev/null || fail "the merged file was refused: $(cat "$work/err")"
  [[ ,$(head -1 "$work/log.stdin" | cut -d= -f2-), == *,a/b,c/d,* ]] || fail "merging lost a removal: $(cat "$work/log.stdin")"
  [[ $(grep -c '^marker ' "$work/config/revoked") == 1 ]] || fail "the merged file kept its old markers"
  # A list of tenant.sh's, on an app without a marker: taken, and said.
  sed '/^marker /d' "$work/config/revoked" > "$work/revoked.old" && cp "$work/revoked.old" "$work/config/revoked"
  echo GROTZ_REVOKED > "$work/log.names"
  fresh
  tenant rotate-key o/repo > /dev/null || fail "the first change with a marker failed: $(cat "$work/err")"
  grep -q 'taken for the newest' "$work/err" || fail "did not say that it took the file for the newest"
  [[ $(grep -c '^GROTZ_LIST_' "$work/log.names") == 1 && $(grep -c '^marker ' "$work/config/revoked") == 1 ]] || fail "no marker"

  if tenant show solo; then fail "show of an old tenant exited 0"; fi
  grep -q 'tenant.sh still' "$work/err" || fail "did not point to tenant.sh"
  echo "test/tenant.sh: ok, with $GROTZ"
  exit
fi
# 14. `grotz tenant` keeps the list as soon as its marker is on the app.
cp "$work/config/revoked" "$work/revoked.good"
echo GROTZ_LIST_1_ab >> "$work/log.names"
old_list_refused
# Also when that happens while this waits.
sed -i.bak '/^GROTZ_LIST_/d' "$work/log.names"
# shellcheck disable=SC2016
sed -i.bak 's/^  machine)$/  machine) echo GROTZ_LIST_1_ab >> "$FAKE_LOG.names"/' "$work/bin/fly"
fresh
if tenant rotate-key z/z > /dev/null; then fail "set the list over one that grotz had set meanwhile"; fi
[[ $(count '^machine list') == 1 && $(count '^secrets import') == 0 ]] || fail "did not look again before setting the list"
mv "$work/bin/fly.bak" "$work/bin/fly"
cp "$work/revoked.good" "$work/config/revoked"
fresh
[[ $(tenant show solo) == *'x-grotz-key=SECRETKEY'* ]] || fail "show of an old tenant"
tenant rotate-key solo > /dev/null || fail "rotate-key of an old tenant failed"
[[ $(cat "$work/log.stdin") == GROTZ_KEY=* ]] || fail "an old tenant's key was not set"
echo "test/tenant.sh: ok"
