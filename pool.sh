#!/bin/bash
# The one pool of executor machines beside the main app, for all tenants (README, "A second machine").
# Needs `fly`, signed in, `jq`, `openssl`, and for `deploy` Docker. Run it from a copy of this repository: it
# deploys the fly.toml, Dockerfile and fly-executor.toml.in next to it.
#
#   pool.sh [--dry-run] status
#   pool.sh [--dry-run] count N [--yes]
#   pool.sh [--dry-run] deploy
#   pool.sh [--dry-run] adopt-executor APP
#   pool.sh [--dry-run] adopt-main APP --yes
#   pool.sh deploy-executors
#
# Each executor is its own app, since Fly mounts a volume only in its app. The main app's name and key are
# in $GROTZ_CONFIG_DIR (default ~/.config/grotz), in the files `app` and `key`. The pool is in the file
# `pool` there, mode 600: executors=APP,APP in waking order, main_before=APP,APP (those that adopt-main
# took), link=, what was last set on the main app, and keyed=ID:APP,APP, who has the main app's key as it is
# now (ID is a hash of it).
#
# `count N` makes or removes executors until there are N, at most $GROTZ_MAX_EXECUTORS (4). The last ones
# go first, with their volumes, which takes --yes. `deploy` deploys the main app from this copy, then every
# executor on its image. `adopt-executor` takes in an app that is an executor already, `adopt-main` one that
# was a grotz of its own: it becomes an executor on the volume it has, whose cache and results are deleted,
# and loses its public addresses.
#
# Every command first waits until nobody builds if it would restart a machine (GROTZ_DEPLOY_NOW=1 doesn't),
# and does only what is not done yet, so after a failure run it again. --dry-run reads from Fly and prints
# what would change something. GROTZ_FLY_ORG, if set, is the organization to create apps in.
#
# `deploy-executors` is for deploy.yml: the last half of `deploy`, for the apps in FLY_APP and FLY_EXECUTORS
# (comma-separated), without the files. It can't open the main app's private link, so it fails if that
# would be needed.
#
# An app's name is a secret (README): what fly prints is shown only if a step fails, with names and key
# blotted out. Only status, a dry run and a refusal to remove something name apps, on this terminal.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
config=${GROTZ_CONFIG_DIR:-$HOME/.config/grotz}
state=$config/pool
fly=${FLY:-fly}
export FLY=$fly # for wait-idle.sh
max=${GROTZ_MAX_EXECUTORS:-4}
gib=$((1 << 30))
# As start-executor.sh's default, for the actions' working files.
exec_space=$((4 * gib))
dry=
ci=
unfinished=
main="" key="" link="" executors=() main_before=() keyed=() key_id=""

work=$(mktemp -d)
finish() {
  local status=$?
  rm -rf "$work"
  if ((status != 0)) && [[ -n $unfinished ]]; then echo "pool.sh: $unfinished" >&2; fi
}
trap finish EXIT

die() {
  echo "pool.sh: $*" >&2
  exit 1
}
say() { echo "pool.sh: $*" >&2; }
usage() {
  sed -n '/^#   pool.sh/s/^# *//p' "${BASH_SOURCE[0]}" >&2
  exit 2
}

# Blots out the apps' names and the key in whatever is on stdin.
redact() {
  local text word
  text=$(cat)
  for word in "$main" "$key" ${executors[@]+"${executors[@]}"}; do
    if [[ -n $word ]]; then text=${text//"$word"/'<redacted>'}; fi
  done
  printf '%s\n' "$text"
}

# fly_out ARGS...: fly's stdout, for reading. On failure, what it said and its status.
fly_out() {
  local status=0
  "$fly" "$@" > "$work/out" 2> "$work/err" < /dev/null || status=$?
  if ((status != 0)); then
    cat "$work/out" "$work/err" | redact >&2
    return "$status"
  fi
  cat "$work/out"
}
# fly_do ARGS...: a command that changes something. A dry run prints it.
fly_do() {
  if [[ -n $dry ]]; then
    printf 'fly'
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  fly_out "$@" > /dev/null
}
# import LINES ARGS...: `fly secrets import ARGS...` with LINES on stdin, so that no secret is an argument.
import() {
  local lines=$1 status=0
  shift
  if [[ -n $dry ]]; then
    printf 'fly secrets import'
    printf ' %q' "$@"
    if [[ $lines == GROTZ_KEY=* ]]; then lines='GROTZ_KEY=<redacted>'; fi
    printf ' # %s\n' "${lines//$'\n'/ }"
    return 0
  fi
  "$fly" secrets import "$@" <<< "$lines" > "$work/out" 2>&1 || status=$?
  if ((status != 0)); then
    redact < "$work/out" >&2
    return "$status"
  fi
}

# has WANT ITEM...: whether WANT is one of them.
has() {
  local want=$1 item
  shift
  for item in "$@"; do
    if [[ $item == "$want" ]]; then return 0; fi
  done
  return 1
}
in_pool() { has "$1" ${executors[@]+"${executors[@]}"}; }
was_main() { has "$1" ${main_before[@]+"${main_before[@]}"}; }
join() { local IFS=,; echo "$*"; }

load() {
  [[ -s $config/app && -s $config/key ]] || die "the main app's name and key must be in $config/app and $config/key"
  main=$(< "$config/app")
  key=$(< "$config/key")
  key_id=$(printf %s "$key" | shasum -a 256 | cut -c1-16)
  [[ -f $state ]] || return 0
  local line
  while IFS= read -r line; do
    case $line in
      executors=*) IFS=, read -r -a executors <<< "${line#executors=}" ;;
      main_before=*) IFS=, read -r -a main_before <<< "${line#main_before=}" ;;
      link=*) link=${line#link=} ;;
      "keyed=$key_id:"*) IFS=, read -r -a keyed <<< "${line#*:}" ;;
    esac
  done < "$state"
}
save() {
  [[ -z $dry ]] || return 0
  (umask 077 && printf 'executors=%s\nmain_before=%s\nlink=%s\nkeyed=%s\n' "$(join ${executors[@]+"${executors[@]}"})" \
    "$(join ${main_before[@]+"${main_before[@]}"})" "$link" "$key_id:$(join ${keyed[@]+"${keyed[@]}"})" > "$state.tmp")
  mv "$state.tmp" "$state"
}

wait_idle() {
  if [[ -n $dry ]]; then
    echo "# wait until no machine of $1 runs"
  elif [[ -z ${GROTZ_DEPLOY_NOW:-} ]]; then
    "$root/wait-idle.sh" "$1" >&2
  fi
}

app_exists() {
  local apps
  apps=$(fly_out apps list --json) || die "the apps can't be listed"
  jq -e --arg app "$1" 'any(.[]; (.Name // .name) == $app)' <<< "$apps" > /dev/null
}

# read_machine APP: sets machine to its one machine, or to {}.
read_machine() {
  local all
  all=$(fly_out machine list --app "$1" --json) || die "an app's machines can't be listed"
  (($(jq length <<< "$all") <= 1)) || die "an app has more than one machine; this is for apps with one"
  machine=$(jq '.[0] // {}' <<< "$all")
}
of_machine() { jq -r "$1 // empty" <<< "$machine"; }
# Without the digest, which not every command adds.
machine_image() { jq -r '.config.image // "" | sub("@.*"; "")' <<< "$machine"; }

# read_volume APP: sets volume (its name) and volume_gb, or to nothing if it has none.
read_volume() {
  local all
  all=$(fly_out volumes list --app "$1" --json) || die "an app's volumes can't be listed"
  all=$(jq '[.[] | select((.state // "") | test("destroy") | not)]' <<< "$all")
  (($(jq length <<< "$all") <= 1)) || die "an app has more than one volume; remove those that its machine doesn't use first"
  volume=$(jq -r '.[0].name // empty' <<< "$all")
  volume_gb=$(jq -r '.[0].size_gb // empty' <<< "$all")
}

# cache_bytes GB: how much of a volume the cache may take: 85% less the room for actions. The rest is for the
# file system itself, what it keeps for root, and logs. Of 40 GB that is 30.
cache_bytes() {
  local bytes=$(($1 * gib * 85 / 100 - exec_space))
  ((bytes >= 10 * gib)) || die "a volume of $1 GB is too small for an executor"
  echo "$bytes"
}

# private_only APP: a private flycast address, where the main machine wakes it, and no other.
private_only() {
  local ips address
  ips=$(fly_out ips list --app "$1" --json) || die "an app's addresses can't be listed"
  if ! jq -e 'any(.[]; (.Type // .type) == "private_v6")' <<< "$ips" > /dev/null; then
    fly_do ips allocate-v6 --private --app "$1"
  fi
  for address in $(jq -r '.[] | select((.Type // .type) != "private_v6") | (.Address // .address)' <<< "$ips"); do
    fly_do ips release "$address" --app "$1"
  done
}

# prepare APP: everything an executor needs before it is deployed.
prepare() {
  local app=$1 org=() names
  [[ -z ${GROTZ_FLY_ORG:-} ]] || org=(--org "$GROTZ_FLY_ORG")
  if ! app_exists "$app"; then
    ! was_main "$app" || die "an adopted app is gone from Fly; take it out of $state"
    fly_do apps create "$app" ${org[@]+"${org[@]}"}
    if [[ -n $dry ]]; then
      fly_do ips allocate-v6 --private --app "$app"
      fly_do volumes create executor_data --app "$app" --region iad --size 40 --yes
      machine='{}' volume=executor_data volume_gb=40
      return 0
    fi
  fi
  # Before the deploy, which would give an app without an address a public one.
  private_only "$app"
  read_volume "$app"
  if [[ -z $volume ]]; then
    ! was_main "$app" || die "an adopted app has no volume"
    fly_do volumes create executor_data --app "$app" --region iad --size 40 --yes
    volume=executor_data volume_gb=40
  fi
  if was_main "$app"; then
    # The database, the private link and the executors it had as a main machine.
    names=$(fly_out secrets list --app "$app" --json) || die "an app's secrets can't be listed"
    names=$(jq -r '[.[] | (.Name // .name) | select(. != "GROTZ_KEY")] | join(" ")' <<< "$names")
    # shellcheck disable=SC2086 # names of secrets have no spaces
    [[ -z $names ]] || fly_do secrets unset $names --stage --app "$app"
  fi
  read_machine "$app"
}

# read_image: sets image to what the main machine runs and image_id to the id that an executor must match.
read_image() {
  read_machine "$main"
  image=$(of_machine .config.image)
  local id
  id=$(of_machine .id)
  [[ -n $image && -n $id ]] || die "the main machine can't be read"
  # From the image itself if it was built here, which wakes nothing.
  local name container
  for name in "$image" "${image%@*}"; do
    if container=$(docker create --pull never --platform linux/amd64 "$name" 2> /dev/null); then
      docker cp "$container:/etc/image-id" "$work/image-id" > /dev/null 2>&1 || true
      docker rm "$container" > /dev/null 2>&1 || true
      if [[ -s $work/image-id ]]; then
        image_id=$(shasum -a 256 "$work/image-id" | cut -d' ' -f1)
        return 0
      fi
    fi
  done
  if [[ -n $dry ]]; then
    echo "# start the main machine and read its image id over ssh"
    image_id=IMAGE_ID
    return 0
  fi
  "$fly" machine start "$id" --app "$main" > /dev/null 2>&1 || true
  fly_do machine wait "$id" --app "$main" --state started --wait-timeout 2m
  for _ in {1..12}; do
    image_id=$("$fly" ssh console --app "$main" -C 'sha256sum /etc/image-id' 2> /dev/null < /dev/null \
      | grep -oE '^[0-9a-f]{64}' | tail -1 || true)
    [[ -z $image_id ]] || return 0
    sleep 5
  done
  die "the main machine's image id can't be read"
}

# deploy_executor APP: on the main machine's image, if it isn't already. Uses what prepare read of its volume
# and machine, and sets address.
deploy_executor() {
  local app=$1 bytes drop="" before line file=$work/executor.toml
  before=$(of_machine .private_ip)
  bytes=$(cache_bytes "$volume_gb")
  if was_main "$app" || [[ $(of_machine .config.env.DROP_MAIN_DATA) == yes ]]; then drop=yes; fi
  address=$before
  if [[ -n $before && $(of_machine .config.env.ROLE) == executor \
    && $(of_machine .config.env.MAIN_HOST) == "$main.internal" \
    && $(of_machine .config.env.MAIN_IMAGE_ID) == "$image_id" \
    && $(of_machine .config.env.CACHE_BYTES) == "$bytes" \
    && $(of_machine .config.env.DROP_MAIN_DATA) == "$drop" \
    && $(machine_image) == "${image%@*}" ]] \
    && { [[ -n $ci ]] || has "$app" ${keyed[@]+"${keyed[@]}"}; }; then
    return 0
  fi
  sed -e "s|^app = .*|app = \"$app\"|" \
    -e "s|^  MAIN_HOST = .*|  MAIN_HOST = \"$main.internal\"|" \
    -e "s|^  EXECUTOR_NAME = .*|  EXECUTOR_NAME = \"$app.internal\"|" \
    -e "s|^  MAIN_IMAGE_ID = .*|  MAIN_IMAGE_ID = \"$image_id\"|" \
    -e "s|^  CACHE_BYTES = .*|  CACHE_BYTES = \"$bytes\"|" \
    -e "s|^  DROP_MAIN_DATA = .*|  DROP_MAIN_DATA = \"$drop\"|" \
    -e "s|^  source = .*|  source = \"$volume\"|" \
    "$root/fly-executor.toml.in" > "$file"
  ! grep -q REPLACED_BY_THE_DEPLOY_SCRIPT "$file" || die "fly-executor.toml.in has a field this doesn't fill"
  for line in "source = \"$volume\"" "CACHE_BYTES = \"$bytes\"" "DROP_MAIN_DATA = \"$drop\""; do
    grep -qxF "  $line" "$file" || die "fly-executor.toml.in lacks a field this fills"
  done
  # The executor takes wake requests with the main machine's key only.
  [[ -n $ci ]] || import "GROTZ_KEY=$key" --stage --app "$app"
  if [[ -n $dry ]]; then echo "# volume $volume, $volume_gb GB: a cache of $((bytes / gib)) GB${drop:+; its first start deletes what it kept as a main machine}"; fi
  [[ -z $before ]] || wait_idle "$app" # it may be running actions
  fly_do deploy --app "$app" --config "$file" --image "$image" --ha=false --yes
  if [[ -n $dry ]]; then
    address=${before:-ADDRESS}
    return 0
  fi
  for _ in {1..60}; do
    read_machine "$app"
    address=$(of_machine .private_ip)
    [[ -z $address ]] || break
    sleep 5
  done
  [[ -n $address ]] || die "an executor has no private address"
}

# apply: brings every executor of the pool to what it should be, then the main app's private link.
apply() {
  local app names=() addresses=() ports=""
  if ((${#executors[@]} > 0)); then
    read_image
    for app in "${executors[@]}"; do
      prepare "$app"
      deploy_executor "$app"
      if ! has "$app" ${keyed[@]+"${keyed[@]}"}; then
        keyed+=("$app")
        save
      fi
      [[ -n $dry ]] || private_only "$app"
      names+=("$app.flycast")
      addresses+=("$address")
    done
    ports=8980,8981,6379
  fi
  # Secrets, not [env]: they must outlive the main app's next deploy. An empty list closes the link.
  local new
  new="PRIVATE_PORTS=$ports PRIVATE_ALLOW=$(join ${addresses[@]+"${addresses[@]}"}) EXECUTORS=$(join ${names[@]+"${names[@]}"})"
  if [[ $new == "$link" ]]; then
    say "the main app's private link is as it was"
  else
    # This restarts the main machine.
    wait_idle "$main"
    # Forgotten first, so that a failure here is made good by the next run.
    link=""
    save
    import "${new// /$'\n'}" --app "$main"
    link=$new
    save
  fi
  say "${dry:+would have }${#executors[@]} executor(s)${dry:+; nothing was changed}"
}

reminder() {
  [[ -z $dry ]] || return 0
  say "if deploy.yml deploys the pool, tell it who is in it now:"
  if ((${#executors[@]} == 0)); then
    say "  gh secret delete FLY_EXECUTORS"
  else
    say "  sed -n 's/^executors=//p' '$state' | tr -d '\\n' | gh secret set FLY_EXECUTORS"
  fi
}

count() {
  local want=$1 yes=${2:-} app i
  if [[ ! $want =~ ^[0-9]+$ ]] || ((want > max)); then die "N must be 0 to $max (GROTZ_MAX_EXECUTORS)"; fi
  # Looked at before anything is removed. An app that isn't listed may only be out of this account's sight.
  if ((${#executors[@]} > want)); then
    app_exists "$main" || die "the main app isn't among the apps this fly sees; sign in to its account"
  fi
  for ((i = ${#executors[@]} - 1; i >= want; i--)); do
    app=${executors[i]}
    if ! app_exists "$app"; then
      [[ $yes == --yes ]] || die "$app isn't among the apps this fly sees, so it can't be removed; if it is really gone, add --yes to forget it"
      continue
    fi
    read_volume "$app"
    if [[ -n $volume && $yes != --yes ]]; then
      die "this would destroy $app with its volume of $volume_gb GB for good; add --yes"
    fi
  done
  unfinished="not finished; run the same command again"
  while ((${#executors[@]} > want)); do
    i=$((${#executors[@]} - 1))
    app=${executors[i]}
    if app_exists "$app"; then
      wait_idle "$app" # it may be running actions
      fly_do apps destroy "$app" --yes
    fi
    unset "executors[$i]"
    forget_main "$app"
    save
  done
  while ((${#executors[@]} < want)); do
    executors+=("grotz-exec-$(openssl rand -hex 6)")
    save # before it is made, so that it is never lost
  done
  apply
  reminder
}
# forget_main APP: takes it out of main_before.
forget_main() {
  local app kept=()
  for app in ${main_before[@]+"${main_before[@]}"}; do
    [[ $app == "$1" ]] || kept+=("$app")
  done
  main_before=(${kept[@]+"${kept[@]}"})
}

deploy() {
  wait_idle "$main"
  fly_do deploy --local-only --ha=false --app "$main" --config "$root/fly.toml" --yes "$root"
  ((${#executors[@]} > 0)) || return 0
  # An executor on the old image stops when the new main machine wakes it (proxy/scale.go).
  unfinished="the main app was deployed, but not every executor is on its image; those don't run until you finish with: $0 count ${#executors[@]}"
  apply
}

# check_adoption APP: what both kinds have in common. Sets machine and volume.
check_adoption() {
  [[ $1 =~ ^[a-z0-9][a-z0-9-]*$ ]] || die "APP must be the name of a Fly app"
  [[ $1 != "$main" ]] || die "that is the main app"
  in_pool "$1" || ((${#executors[@]} < max)) || die "the pool has $max executors already (GROTZ_MAX_EXECUTORS)"
  app_exists "$1" || die "there is no such app"
  read_volume "$1"
  [[ -n $volume ]] || die "that app has no volume, so there is nothing to keep: destroy it, and use count"
  cache_bytes "$volume_gb" > /dev/null
  read_machine "$1"
}

adopt_executor() {
  check_adoption "$1"
  if [[ $(of_machine .id) != "" && $(of_machine .config.env.ROLE) != executor ]]; then
    die "that app is not an executor; adopt-main turns a main machine into one"
  fi
  unfinished="not finished; run the same command again"
  wait_idle "$1"
  if ! in_pool "$1"; then
    executors+=("$1")
    save
  fi
  apply
  reminder
}

adopt_main() {
  check_adoption "$1"
  if ! was_main "$1"; then
    [[ -n $(of_machine .id) ]] || die "that app has no machine, so what it was can't be told"
    [[ $(of_machine .config.env.ROLE) != executor ]] || die "that app is an executor already; use adopt-executor"
    # fly.toml sets it on every grotz. Any other app would lose its addresses, its secrets and its data.
    [[ -n $(of_machine .config.env.IDLE_MINUTES) ]] || die "that app isn't a grotz (it has no IDLE_MINUTES); it is left alone"
  fi
  [[ ${2:-} == --yes ]] || die "$1 would stop being a grotz of its own: its public addresses go, and the cache and results on its volume of $volume_gb GB are deleted (the volume stays); add --yes"
  unfinished="not finished; run the same command again"
  wait_idle "$1"
  if ! was_main "$1"; then
    executors+=("$1")
    main_before+=("$1")
    save
  fi
  apply
  reminder
}

status() {
  local app n=0 main_image on ips
  read_machine "$main"
  main_image=$(machine_image)
  echo "main: $(of_machine .state)"
  for app in ${executors[@]+"${executors[@]}"}; do
    n=$((n + 1))
    if ! app_exists "$app"; then
      echo "$n $app: not on Fly (finish with: $0 count ${#executors[@]})"
      continue
    fi
    read_machine "$app"
    read_volume "$app"
    ips=$(fly_out ips list --app "$app" --json)
    on="another image than main's"
    if [[ -n $main_image && $(machine_image) == "$main_image" ]]; then on="main's image"; fi
    echo "$n $app: $(of_machine .state), $on, volume ${volume:-none} ${volume_gb:-0} GB, $(jq '[.[] | select((.Type // .type) != "private_v6")] | length' <<< "$ips") public address(es)"
  done
  echo "executors: $n of at most $max; private link $([[ -n $link ]] && echo "set" || echo "not set")"
}

deploy_executors() {
  ci=yes
  main=${FLY_APP:?} key=""
  local app before list=${FLY_EXECUTORS:?}
  IFS=, read -r -a executors <<< "${list//[[:space:]]/}"
  read_image
  for app in "${executors[@]}"; do
    read_volume "$app"
    [[ -n $volume ]] || die "an executor has no volume"
    read_machine "$app"
    before=$(of_machine .private_ip)
    [[ $(of_machine .config.env.ROLE) == executor ]] || die "FLY_EXECUTORS names an app that is not an executor"
    deploy_executor "$app"
    [[ $address == "$before" ]] || die "an executor has a new private address, which the main app doesn't let in; run pool.sh deploy by hand"
  done
  say "${#executors[@]} executor(s) are on the main app's image"
}

if [[ ${1:-} == --dry-run ]]; then dry=yes; shift; fi
cmd=${1:-}
if [[ $cmd == deploy-executors && -z $dry ]]; then
  deploy_executors
  exit
fi
case $cmd:$# in
  status:1 | deploy:1 | count:[23] | adopt-executor:2 | adopt-main:[23]) load ;;
  *) usage ;;
esac
case $cmd in
  status) status ;;
  count) count "$2" "${3:-}" ;;
  deploy) deploy ;;
  adopt-executor) adopt_executor "$2" ;;
  adopt-main) adopt_main "$2" "${3:-}" ;;
esac
