#!/bin/bash
# tenant.sh deploy, with fakes for `fly` and `openssl`: nothing leaves this machine. Needs jq.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/tenants"

# Every call is logged. FAKE_FAIL names a subcommand that fails, such as "deploy --app grotz-main".
cat > "$work/bin/fly" <<'FAKE'
#!/bin/bash
echo "$*" >> "$FAKE_LOG"
if [[ -n ${FAKE_FAIL:-} && $* == *"$FAKE_FAIL"* ]]; then
  echo "fly: $FAKE_FAIL failed (grotz-main)" >&2
  exit 1
fi
case $1 in
  machine)
    case $2 in
      list)
        if [[ $* == *grotz-exec-* ]]; then echo '[{"id":"e1","private_ip":"fdaa::9"}]'
        else echo '[{"id":"m1","state":"stopped","config":{"image":"registry.fly.io/main:new"}}]'; fi ;;
    esac ;;
  ssh) echo "$(printf 'a%.0s' {1..64})  /etc/image-id" ;;
esac
FAKE
printf '#!/bin/bash\necho 0123456789ab\n' > "$work/bin/openssl"
printf '#!/bin/bash\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH" FAKE_LOG="$work/log" GROTZ_TENANT_DIR="$work/tenants"

fail() {
  echo "test/tenant.sh: $*" >&2
  echo "--- log" >&2
  cat "$work/log" >&2 || true
  exit 1
}
count() { grep -c -- "$1" "$work/log" || true; }
tenant() { "$here/tenant.sh" "$@" 2> "$work/err"; }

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
echo "test/tenant.sh: ok"
