#!/bin/bash
# Tenants of grotz. A tenant is a key, not an app: `owner/repo` on the shared pool, whose key comes from
# one root secret (README, "One for each tenant"). Needs `fly`, signed in, `openssl` and, to wait, `jq`.
#
#   tenant.sh [--dry-run] init-root
#   tenant.sh [--dry-run] add OWNER/REPO
#   tenant.sh [--dry-run] rotate-key OWNER/REPO
#   tenant.sh [--dry-run] remove OWNER/REPO --yes
#   tenant.sh [--dry-run] show OWNER/REPO
#   tenant.sh list
#
# A name without a slash is a tenant with its own app, from before the pool. None can be made any more;
# for those that exist (run from a copy of this repository, which `deploy` deploys):
#
#   tenant.sh [--dry-run] rotate-key TENANT
#   tenant.sh [--dry-run] destroy TENANT --yes
#   tenant.sh [--dry-run] executors TENANT COUNT
#   tenant.sh [--dry-run] deploy TENANT
#   tenant.sh show TENANT
#
# The pool's app is named in $GROTZ_APP_FILE (default ~/.config/grotz/app). `init-root` makes the root
# in $GROTZ_ROOT_FILE (~/.config/grotz/root, mode 600) if there is none, and sets it as GROTZ_ROOT.
# Which tenants there are, and each one's generation and whether it is revoked, is kept in
# $GROTZ_REVOKED_FILE (~/.config/grotz/revoked, mode 600): Fly can't give a secret back, so the whole of
# GROTZ_REVOKED is made from that file and set each time. Keep it: without it, revoked keys would work
# again after the next change. Setting a secret restarts the machine, so `init-root` and a change of
# GROTZ_REVOKED wait until it sleeps first (GROTZ_DEPLOY_NOW=1 doesn't). If setting it fails, the same
# command again finishes the change.
#
# `executors` gives an old tenant COUNT executor machines (0 to $GROTZ_MAX_EXECUTORS, default 2), each
# its own app beside the tenant's (README, "A second machine"), that wake when actions queue and stop
# when idle. It creates or destroys apps to reach COUNT, then deploys every executor on the image the
# tenant's machine runs, and opens that machine's private link to them. Run it again after each deploy
# of the tenant's machine: an executor on another image refuses to start. It needs the tenant's
# machine awake for a moment, to read its image id over ssh, and `jq`.
#
# `deploy` redeploys an old tenant's machine from this copy of the repository, then runs `executors`
# with the count kept in the tenant's file, so the executors follow the new image. Use it instead
# of `fly deploy`. It is safe to run again. If the deploy fails, the executors are left alone; if
# the executors step fails, it says so and how to finish, and exits with an error.
#
# An app's name is half of the address, so it is a secret, as a key is: they go to stdout only (add,
# rotate-key, show), and what fly prints is kept out of the logs, shown only if a step fails, with the
# names, keys and root blotted out. An old tenant's app and key are kept in $GROTZ_TENANT_DIR (default
# ~/.config/grotz/tenants), one file per tenant, mode 600, with its executor apps as executors=APP,APP.
# GROTZ_FLY_ORG, if set, is the organization to create executor apps in.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
dir=${GROTZ_TENANT_DIR:-$HOME/.config/grotz/tenants}
app_file=${GROTZ_APP_FILE:-$HOME/.config/grotz/app}
root_file=${GROTZ_ROOT_FILE:-$HOME/.config/grotz/root}
list_file=${GROTZ_REVOKED_FILE:-$HOME/.config/grotz/revoked}
dry=
secret_words=()
executors=()
unset secret # exported by the caller, it would pass the root on to every child
unfinished=

die() {
  echo "tenant.sh: $*" >&2
  exit 1
}
usage() {
  sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed -n '/^#   /s/^# *//p' >&2
  exit 2
}

# Blots out the app name and the key in whatever is on stdin.
redact() {
  local text
  text=$(cat)
  for word in ${secret_words[@]+"${secret_words[@]}"}; do
    text=${text//"$word"/'<redacted>'}
  done
  printf '%s\n' "$text"
}

# fly ARGS...: in a dry run, prints the command. Otherwise runs it with its output held back, and
# shows it (blotted out) only on failure.
fly_do() {
  if [[ -n $dry ]]; then
    printf 'fly'
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  local out status=0
  out=$(fly "$@" 2>&1 < /dev/null) || status=$?
  if ((status != 0)); then
    redact <<< "$out" >&2
    return "$status"
  fi
}

# set_secret NAME VALUE ARGS...: `fly secrets import ARGS...` with NAME=VALUE on stdin.
set_secret() {
  local name=$1 value=$2
  shift 2
  if [[ -n $dry ]]; then
    printf "printf '%s=%%s\\\\n' '<redacted>' | fly secrets import" "$name"
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  local out status=0
  out=$(printf '%s=%s\n' "$name" "$value" | fly secrets import "$@" 2>&1) || status=$?
  if ((status != 0)); then
    printf '%s\n' "$out" | redact >&2
    return "$status"
  fi
}

# stage_key KEY ARGS...: an old tenant's GROTZ_KEY.
stage_key() {
  local key=$1
  shift
  set_secret GROTZ_KEY "$key" "$@"
}

valid_tenant() { [[ $1 =~ ^[a-z0-9][a-z0-9_-]{0,63}$ ]]; }

# load TENANT: sets app and key from the state file.
load() {
  local file=$dir/$1 line
  [[ -f $file ]] || die "no tenant named $1"
  app="" key="" link="" executors=()
  while IFS= read -r line; do
    case $line in
      app=*) app=${line#app=} ;;
      key=*) key=${line#key=} ;;
      link=*) link=${line#link=} ;;
      executors=*) IFS=, read -r -a executors <<< "${line#executors=}" ;;
    esac
  done < "$file"
  [[ -n $app && -n $key ]] || die "the state file of $1 is incomplete"
  secret_words=("$app" "$key" ${executors[@]+"${executors[@]}"})
}
# save TENANT: writes the state file with mode 600, in a directory with mode 700.
save() {
  [[ -n $dry ]] && return 0
  (umask 077 && mkdir -p "$dir")
  chmod 700 "$dir"
  local list
  list=$(IFS=, && echo "${executors[*]+"${executors[*]}"}")
  (umask 077 && printf 'app=%s\nkey=%s\nexecutors=%s\nlink=%s\n' "$app" "$key" "$list" "${link:-}" > "$dir/$1.tmp")
  mv "$dir/$1.tmp" "$dir/$1"
}
# The lines for the project's user.bazelrc (README, "Set up").
bazelrc() {
  printf 'build:fly --remote_executor=grpcs://%s.fly.dev\nbuild:fly --remote_header=x-grotz-key=%s\n' "$app" "$key"
}
report() {
  printf 'app: %s\nurl: grpcs://%s.fly.dev\n' "$app" "$app"
  bazelrc
}

# deploy_main: the tenant's machine, from this copy of the repository.
deploy_main() {
  # Not while somebody builds (wait-idle.sh); GROTZ_DEPLOY_NOW=1 deploys at once.
  if [[ -z $dry && -z ${GROTZ_DEPLOY_NOW:-} ]]; then "$root/wait-idle.sh" "$app" >&2 || return; fi
  fly_do deploy --local-only --ha=false --app "$app" --config "$root/fly.toml" --yes "$root"
}

rotate_key() {
  load_or_dry "$1"
  key=$(openssl rand -hex 32)
  [[ -n $dry ]] || secret_words=("$app" "$key")
  # Not staged: setting the secret restarts the machine with the new key. The executors check wake
  # requests with it.
  stage_key "$key" --app "$app"
  for executor in ${executors[@]+"${executors[@]}"}; do
    stage_key "$key" --app "$executor"
  done
  if [[ -z $dry ]]; then
    save "$1"
    report
  fi
}

destroy() {
  local yes=$2
  [[ $yes == --yes ]] || die "destroy removes the app $1 and its volume for good; add --yes"
  load_or_dry "$1"
  if [[ -f $app_file && $app == "$(cat "$app_file")" ]]; then
    die "$1 is the pool's app, which every pool tenant uses; it is not destroyed from here"
  fi
  # Destroying an app removes its machines, volumes and IPs.
  for executor in ${executors[@]+"${executors[@]}"}; do
    fly_do apps destroy "$executor" --yes
  done
  fly_do apps destroy "$app" --yes
  [[ -n $dry ]] || rm -f "$dir/$1"
}

# fly_out ARGS...: fly's stdout, for reading; on failure its output, blotted out, and the status.
fly_out() {
  local out status=0
  out=$(fly "$@" 2>&1 < /dev/null) || status=$?
  if ((status != 0)); then
    redact <<< "$out" >&2
    return "$status"
  fi
  printf '%s\n' "$out"
}

# set_executors TENANT COUNT [deploy]: see the usage above. With `deploy`, the tenant's machine keeps a
# private link that is as it was.
set_executors() {
  local tenant=$1 count=$2 deploy=${3:-} max=${GROTZ_MAX_EXECUTORS:-2} org=()
  if [[ ! $count =~ ^[0-9]+$ ]] || ((count > max)); then die "COUNT must be 0 to $max (GROTZ_MAX_EXECUTORS)"; fi
  load_or_dry "$tenant"
  [[ -z ${GROTZ_FLY_ORG:-} ]] || org=(--org "$GROTZ_FLY_ORG")
  # Fewer: the last ones go. The main machine's link is narrowed below.
  while ((${#executors[@]} > count)); do
    local last=$((${#executors[@]} - 1)) # macOS's bash has no executors[-1]
    fly_do apps destroy "${executors[$last]}" --yes
    unset "executors[$last]"
    save "$tenant"
  done
  # More: an app, its key, a private flycast address and no public one, and the volume for its cache.
  while ((${#executors[@]} < count)); do
    local new
    new=grotz-exec-$(openssl rand -hex 6)
    secret_words+=("$new")
    executors+=("$new")
    save "$tenant" # first, so that an app that was made is never lost
    fly_do apps create "$new" ${org[@]+"${org[@]}"}
    stage_key "$key" --stage --app "$new"
    fly_do ips allocate-v6 --private --app "$new"
    fly_do volumes create executor_data --app "$new" --region iad --size 40 --yes
  done
  local names=() addresses=()
  if ((count > 0)); then
    # The image the tenant's machine runs, and its id, which only the machine can tell.
    local machine image image_id
    if [[ -n $dry ]]; then
      machine=MACHINE image=IMAGE image_id=IMAGE_ID
      printf 'fly machine start MACHINE --app %q, then: fly ssh console --app %q -C %q\n' "$app" "$app" 'sha256sum /etc/image-id'
    else
      machine=$(fly_out machine list --app "$app" --json | jq -r '.[0].id')
      image=$(fly_out machine list --app "$app" --json | jq -r '.[0].config.image')
      [[ -n $machine && $machine != null && -n $image && $image != null ]] || die "could not read the tenant's machine"
      fly machine start "$machine" --app "$app" > /dev/null 2>&1 || true
      fly_do machine wait "$machine" --app "$app" --state started --wait-timeout 2m
      image_id=
      for _ in {1..12}; do
        image_id=$(fly ssh console --app "$app" -C 'sha256sum /etc/image-id' 2> /dev/null \
          | grep -oE '^[0-9a-f]{64}' | tail -1 || true)
        [[ -n $image_id ]] && break
        sleep 5
      done
      [[ -n $image_id ]] || die "could not read the image id of the tenant's machine"
    fi
    local executor config
    for executor in "${executors[@]}"; do
      config=$(mktemp)
      sed -e "s|^app = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|app = \"$executor\"|" \
        -e "s|MAIN_HOST = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|MAIN_HOST = \"$app.internal\"|" \
        -e "s|EXECUTOR_NAME = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|EXECUTOR_NAME = \"$executor.internal\"|" \
        -e "s|MAIN_IMAGE_ID = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|MAIN_IMAGE_ID = \"$image_id\"|" \
        "$root/fly-executor.toml.in" > "$config"
      ! grep -q REPLACED_BY_THE_DEPLOY_SCRIPT "$config" || die "fly-executor.toml.in has a field this doesn't fill"
      fly_do deploy --app "$executor" --config "$config" --image "$image" --ha=false --yes
      rm -f "$config"
      names+=("$executor.flycast")
      if [[ -n $dry ]]; then
        addresses+=("ADDRESS")
      else
        local address=
        for _ in {1..60}; do
          address=$(fly_out machine list --app "$executor" --json | jq -r '.[0].private_ip // empty' || true)
          [[ -n $address ]] && break
          sleep 5
        done
        [[ -n $address ]] || die "an executor has no private address"
        addresses+=("$address")
      fi
    done
  fi
  # The tenant's machine: its private link open to these executors only, and their names to wake.
  # Secrets, not [env]: they must outlive its next deploy from fly.toml. An empty list closes the link.
  local ports=
  ((count == 0)) || ports=8980,8981,6379
  local new_link
  new_link=$(printf 'PRIVATE_PORTS=%s PRIVATE_ALLOW=%s EXECUTORS=%s' "$ports" \
    "$(IFS=, && echo "${addresses[*]+"${addresses[*]}"}")" "$(IFS=, && echo "${names[*]+"${names[*]}"}")")
  if [[ -n $dry ]]; then
    [[ -z $deploy ]] || echo "# only if the private link changed:"
    printf 'fly secrets import --app %q <<< %q\n' "$app" "${new_link// /$'\n'}"
  elif [[ -n $deploy && $new_link == "${link:-}" ]]; then
    # Setting it again would restart the machine a second time, with the executors already at work.
    echo "tenant.sh: $tenant has $count executor(s), and its private link is as it was"
  else
    local out status=0
    # Forgotten first, so that a failure here is made good by the next run.
    link=""
    save "$tenant"
    out=$(fly secrets import --app "$app" <<< "${new_link// /$'\n'}" 2>&1) || status=$?
    if ((status != 0)); then
      redact <<< "$out" >&2
      return "$status"
    fi
    link=$new_link
    save "$tenant"
    echo "tenant.sh: $tenant has $count executor(s)"
  fi
}

# redeploy TENANT: see the usage above.
redeploy() {
  local tenant=$1
  load_or_dry "$tenant"
  deploy_main
  local count=${#executors[@]}
  # Without executors on the new image, the tenant has none: they refuse to start on another image.
  # So a failure from here on is said out loud, with the way to finish.
  unfinished="$tenant was deployed, but its $count executor(s) are not on the new image; they will not start until you run: $0 executors $tenant $count"
  trap 'status=$?; ((status == 0)) || echo "tenant.sh: $unfinished" >&2' EXIT
  if ((count > 0)); then
    set_executors "$tenant" "$count" deploy
  fi
}

show() {
  load "$1"
  report
}

# In a dry run the tenant needn't exist: use a stand-in name.
load_or_dry() {
  if [[ -n $dry && ! -f $dir/$1 ]]; then
    app=grotz-0123456789ab key=
    echo "# dry run: no state for $1, so the app name below is a stand-in" >&2
  else
    load "$1"
  fi
}

# Pool tenants. The rules for names, keys and GROTZ_REVOKED are the proxy's.

valid_pool_tenant() {
  local LC_ALL=C
  ((${#1} <= 200)) && [[ $1 =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]]
}

# pool_app: sets app to the pool's.
pool_app() {
  if [[ ! -f $app_file ]]; then
    [[ -n $dry ]] || die "no app name in $app_file"
    app=grotz-0123456789ab
    echo "# dry run: no $app_file, so the app name is a stand-in" >&2
  else
    app=$(cat "$app_file")
  fi
  [[ $app =~ ^[a-z0-9-]+$ ]] || die "$app_file does not hold an app name"
  secret_words+=("$app")
}

# load_root: sets secret to the root.
load_root() {
  local LC_ALL=C
  if [[ ! -f $root_file ]]; then
    [[ -n $dry ]] || die "no root in $root_file; run '$0 init-root', or copy the one GROTZ_ROOT was set from"
    secret=
    return 0
  fi
  # Group and others must have no access.
  [[ $(ls -ldL "$root_file") == -r[w-]-------* ]] || die "$root_file is open to others; chmod 600 it"
  secret=$(cat "$root_file")
  # Not every character: `fly secrets import` drops quotes and what follows a #.
  [[ $secret =~ ^[A-Za-z0-9+/=_.-]{32,}$ ]] || die "$root_file does not hold a root: at least 32 characters, only letters, digits and + / = _ . -"
  secret_words+=("$secret")
}

# bytes_of TEXT: sets bytes to its byte values.
bytes_of() {
  local LC_ALL=C text=$1 i code
  bytes=()
  for ((i = 0; i < ${#text}; i++)); do
    printf -v code '%d' "'${text:i:1}"
    bytes+=($((code & 255))) # bash 3.2 reads bytes over 127 as negative
  done
}

# escapes HEX: the same bytes as \xHH, for printf %b.
escapes() {
  local hex=$1 i
  for ((i = 0; i < ${#hex}; i += 2)); do printf '\\x%s' "${hex:i:2}"; done
}

sha256_hex() { openssl dgst -sha256 | sed 's/^.*= *//'; }

# hmac_sha256 KEY MESSAGE: in lower-case hex (RFC 2104). openssl takes an HMAC key only as an argument,
# where `ps` shows it to every user. So the two hashes are made here: the key and its pads pass only
# through this shell's own printf, which starts no process, and openssl reads them from a pipe.
hmac_sha256() {
  local message=$2 bytes inner="" outer="" byte i hex
  bytes_of "$1"
  if ((${#bytes[@]} > 64)); then
    hex=$(printf '%s' "$1" | sha256_hex)
    bytes=()
    for ((i = 0; i < 64; i += 2)); do bytes+=($((16#${hex:i:2}))); done
  fi
  for ((i = 0; i < 64; i++)); do
    byte=${bytes[i]:-0}
    printf -v hex '\\x%02x' $((byte ^ 0x36))
    inner+=$hex
    printf -v hex '\\x%02x' $((byte ^ 0x5c))
    outer+=$hex
  done
  hex=$({ printf '%b' "$inner" && printf '%s' "$message"; } | sha256_hex)
  [[ ${#hex} == 64 ]] || return 1
  { printf '%b' "$outer" && printf '%b' "$(escapes "$hex")"; } | sha256_hex
}

# tenant_key ROOT TENANT GENERATION
tenant_key() {
  local message=grotz-key/v1/$2
  (($3 == 0)) || message+="#$3"
  hmac_sha256 "$1" "$message"
}

# The list file has a line for each tenant: NAME GENERATION live|revoked [CHANGE], where CHANGE is the
# command whose change may not be on the app yet. Read whole and checked, because a line that got lost
# would let a revoked key work again.
read_list() {
  [[ -e $list_file ]] || return 0
  # Those lines tell an older copy of the list from the newest, and this doesn't know how to keep them.
  ! grep -q '^marker ' "$list_file" || die "$list_file is kept by 'grotz tenant' now; use that (README)"
  LC_ALL=C awk '
    (NF != 3 && NF != 4) || $1 !~ /^[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+$/ || $2 !~ /^[0-9]+$/ \
      || ($3 != "live" && $3 != "revoked") || seen[$1]++ { exit 1 }
    { print }' "$list_file" || die "$list_file is not as this wrote it; fix it before changing anything"
}

# entry TENANT: sets generation, state and change; state is empty for a tenant that isn't listed.
entry() {
  local list name g s c
  generation=0 state="" change=""
  list=$(read_list) || exit 1
  while read -r name g s c; do
    [[ $name != "$1" ]] || { generation=$g state=$s change=$c; }
  done <<< "$list"
}

# no_marker NAMES: refuses if they have a marker of `grotz tenant`, which then keeps the list. The file here may be from
# before that, and setting it would let keys work again that were revoked since.
no_marker() {
  ! grep -q GROTZ_LIST_ <<< "$1" \
    || die "the app's list of revoked tenants is kept by 'grotz tenant' now, and $list_file may be older; use that (README)"
}

# need_list: refuses to change anything when the app has a list that this file isn't, or the list file is gone but the
# app has one. A list made anew would leave out who was revoked, and their keys would work again.
need_list() {
  [[ -z $dry ]] || return 0
  read_list > /dev/null # a broken one needs no look at the app
  local names
  names=$(fly_out secrets list --app "$app") || die "the app's secrets could not be listed to see whether $list_file is the newest list"
  no_marker "$names"
  [[ ! -e $list_file ]] || return 0
  if grep -qw GROTZ_REVOKED <<< "$names"; then
    die "the app has a GROTZ_REVOKED but there is no $list_file; copy that file here first (without it, revoked keys would work again)"
  fi
}

# write_list: replaces the list file with stdin, whole or not at all.
write_list() {
  local tmp
  tmp=$(umask 077 && mktemp "$list_file.XXXXXX")
  LC_ALL=C sort > "$tmp" # the same order on every machine
  mv "$tmp" "$list_file"
}

# put TENANT GENERATION STATE [CHANGE]
put() {
  [[ -z $dry ]] || return 0
  local list
  list=$(read_list) || exit 1
  { printf '%s\n' "$list" | awk -v name="$1" 'NF && $1 != name'; echo "$*"; } | write_list
}

# One change at a time: two at once could lose a revocation.
lock() {
  [[ -z $dry ]] || return 0
  (umask 077 && mkdir -p "$(dirname "$list_file")")
  mkdir "$list_file.lock" 2> /dev/null \
    || die "another tenant.sh is changing $list_file; if none is running, remove the directory $list_file.lock"
  trap 'rmdir "$list_file.lock"' EXIT
}

# wait_for_sleep: setting a secret restarts the machine, and a running build would lose it.
wait_for_sleep() {
  if [[ -n $dry ]]; then
    [[ -n ${GROTZ_DEPLOY_NOW:-} ]] || echo "wait-idle.sh '<redacted>'"
    return 0
  fi
  [[ -z ${GROTZ_DEPLOY_NOW:-} ]] || return 0
  echo "tenant.sh: setting a secret restarts the machine, so waiting until it sleeps (GROTZ_DEPLOY_NOW=1 doesn't)" >&2
  "$root/wait-idle.sh" "$app" >&2
}

# apply_secret NAME VALUE: on the pool's app. In a dry run neither is shown.
apply_secret() {
  wait_for_sleep || return
  if [[ -n $dry ]]; then
    printf "printf '%s=%%s\\\\n' '<redacted>' | fly secrets import --app '<redacted>'\n" "$1"
    return 0
  fi
  if [[ $1 == GROTZ_REVOKED ]]; then
    # Again, as the wait can be long.
    local names
    names=$(fly_out secrets list --app "$app") || return
    (no_marker "$names") || return
  fi
  set_secret "$1" "$2" --app "$app"
}

# push_list COMMAND: sets GROTZ_REVOKED from the list file.
push_list() {
  local list value
  list=$(read_list) || exit 1
  # A tenant that isn't in the secret has generation 0.
  value=$(printf '%s\n' "$list" | awk '
    $3 == "revoked" { out = out sep $1; sep = "," }
    $3 == "live" && $2 > 0 { out = out sep $1 "=" $2; sep = "," }
    END { print out }')
  if ! apply_secret GROTZ_REVOKED "$value"; then
    local meanwhile=
    [[ $1 == add* ]] && meanwhile=" If its removal never went through, the old key still works." \
      || meanwhile=" Until then the old key still works."
    echo "tenant.sh: the change is NOT live: GROTZ_REVOKED was not set.$meanwhile It is kept in $list_file; run '$0 $1' again to finish." >&2
    exit 1
  fi
  [[ -n $dry ]] || printf '%s\n' "$list" | awk 'NF { print $1, $2, $3 }' | write_list
}

# report_pool TENANT GENERATION: the key and the lines for the project's user.bazelrc.
report_pool() {
  local key address=$app
  if [[ -n $dry ]]; then
    key='<redacted>' address='<redacted>'
  else
    key=$(tenant_key "$secret" "$1" "$2") || die "openssl could not make the key"
  fi
  printf 'tenant: %s\nkey: %s\n' "$1" "$key"
  printf 'build:fly --remote_executor=grpcs://%s.fly.dev\n' "$address"
  printf 'build:fly --remote_header=x-grotz-tenant=%s\n' "$1"
  printf 'build:fly --remote_header=x-grotz-key=%s\n' "$key"
}

add() {
  pool_app
  load_root
  lock
  need_list
  entry "$1"
  if [[ -z $state ]]; then
    put "$1" 0 live # generation 0 needs nothing on the app
  elif [[ $state == revoked ]]; then
    generation=$((generation + 1))
    put "$1" "$generation" live add
    push_list "add $1"
  elif [[ -n $change ]]; then
    push_list "add $1"
  fi
  report_pool "$1" "$generation"
}

rotate_pool_key() {
  pool_app
  load_root
  lock
  need_list
  entry "$1"
  if [[ -z $state ]]; then
    [[ -n $dry ]] || die "no tenant named $1; add it first"
    state=live
  fi
  [[ $state == live ]] || die "$1 is revoked; '$0 add $1' gives it a new key"
  # A rotation that isn't live yet is finished, not followed by another.
  if [[ $change != rotate-key ]]; then
    generation=$((generation + 1))
    put "$1" "$generation" live rotate-key
  fi
  push_list "rotate-key $1"
  report_pool "$1" "$generation"
}

remove() {
  [[ $2 == --yes ]] || die "remove revokes the key of $1; add --yes"
  pool_app
  lock
  need_list
  entry "$1"
  if [[ $state == revoked && -z $change ]]; then
    echo "tenant.sh: $1 is revoked already"
    return 0
  fi
  [[ -n $state ]] || echo "tenant.sh: $1 was not added here; revoking it all the same" >&2
  put "$1" "$generation" revoked remove
  push_list "remove $1 --yes"
  [[ -n $dry ]] || echo "tenant.sh: $1 is revoked"
}

show_pool() {
  pool_app
  load_root
  entry "$1"
  if [[ -z $state ]]; then
    [[ -n $dry ]] || die "no tenant named $1"
    state=live
  fi
  [[ -z $change ]] || echo "tenant.sh: the last change of $1 is NOT live yet; run '$0 $change $1$([[ $change != remove ]] || echo ' --yes')' to finish" >&2
  if [[ $state == revoked ]]; then
    echo "$1: revoked"
  else
    report_pool "$1" "$generation"
  fi
}

list_tenants() {
  local list
  list=$(read_list) || exit 1
  printf '%s\n' "$list" | awk 'NF { print $1, $3 (NF == 4 ? " (not live yet)" : "") }'
}

init_root() {
  pool_app
  lock
  if [[ ! -f $root_file ]]; then
    if [[ -n $dry ]]; then
      echo "openssl rand -hex 32 > $(printf %q "$root_file")"
    else
      # A root that is on the app but not here was made elsewhere; a new one would end every key.
      local names tmp
      names=$(fly_out secrets list --app "$app") || die "could not list the app's secrets"
      if grep -qw GROTZ_ROOT <<< "$names"; then
        die "the app has a GROTZ_ROOT already; copy that root to $root_file, and the list of revoked tenants to $list_file (a new root would end every tenant's key)"
      fi
      (umask 077 && mkdir -p "$(dirname "$root_file")")
      tmp=$(umask 077 && mktemp "$root_file.XXXXXX")
      openssl rand -hex 32 > "$tmp"
      ln "$tmp" "$root_file" # never over a root that is there
      rm -f "$tmp"
    fi
  fi
  load_root
  if ! apply_secret GROTZ_ROOT "$secret"; then
    echo "tenant.sh: GROTZ_ROOT was not set, so no tenant's key works yet. The root is kept in $root_file; run '$0 init-root' again to finish." >&2
    exit 1
  fi
  [[ -n $dry ]] || echo "tenant.sh: GROTZ_ROOT is set from $root_file"
}

# The pool's commands are moving to a program (README, "One for each tenant"); this stays for the others.
hint() { echo "tenant.sh: 'grotz tenant $1' does this too, and will replace it (README)" >&2; }

# A test sources this for the functions alone.
[[ ${BASH_SOURCE[0]} == "$0" ]] || return 0

[[ ${1:-} == --dry-run ]] && { dry=yes; shift; }
cmd=${1:-}
tenant=${2:-}
case $cmd in
  create) die "no app is made for a tenant any more: run '$0 add owner/repo'" ;;
  list)
    hint list
    list_tenants
    exit
    ;;
  init-root)
    hint init-root
    init_root
    exit
    ;;
esac
[[ -n $cmd && -n $tenant ]] || usage
if [[ $tenant == */* ]]; then
  valid_pool_tenant "$tenant" || die "a tenant is owner/repo, each of letters, digits, ., _ and - (at most 200)"
  case $cmd in
    add | rotate-key | remove | show) hint "$cmd" ;;
  esac
  case $cmd in
    add) add "$tenant" ;;
    rotate-key) rotate_pool_key "$tenant" ;;
    remove) remove "$tenant" "${3:-}" ;;
    show) show_pool "$tenant" ;;
    destroy | executors | deploy) die "$cmd is for a tenant with its own app; $tenant is on the pool" ;;
    *) usage ;;
  esac
else
  valid_tenant "$tenant" || die "tenant names are lowercase letters, digits, - and _ (at most 64), or owner/repo"
  case $cmd in
    rotate-key) rotate_key "$tenant" ;;
    destroy) destroy "$tenant" "${3:-}" ;;
    executors) set_executors "$tenant" "${3:-}" ;;
    deploy) redeploy "$tenant" ;;
    show) show "$tenant" ;;
    add | remove) die "$cmd takes owner/repo" ;;
    *) usage ;;
  esac
fi
