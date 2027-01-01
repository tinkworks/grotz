#!/bin/bash
# Checks the TLA+ specs in docs/verification/ with tlala (docs/verification.md).
#
#   scripts/verify.sh          every config of docs/verification/models.tsv, those that must fail too
#   scripts/verify.sh all      those of models-slow.tsv too, which take minutes
#   scripts/verify.sh tlala    prints the path of the pinned tlala, for anything else it can do
#
# The binary (version in ci/tools.txt, SHA-256 in ci/tools.sha256) is downloaded once, to the user's
# cache folder or $PINNED_DIR. TLALA names another one.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

sum() { if command -v sha256sum > /dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

# tlala_bin: prints the path of the pinned tlala.
tlala_bin() {
  if [[ -n ${TLALA:-} ]]; then
    echo "$TLALA"
    return
  fi
  local target version archive want got tools bin tmp
  case "$(uname -s) $(uname -m)" in
    "Linux x86_64") target=x86_64-unknown-linux-musl ;;
    "Linux aarch64") target=aarch64-unknown-linux-musl ;;
    "Darwin arm64") target=aarch64-apple-darwin ;;
    *) echo "verify.sh: tlala has no binary for $(uname -sm)" >&2; exit 2 ;;
  esac
  version=$(awk '$1 == "tlala" { print $2 }' ci/tools.txt)
  archive=tlala-$target-v$version.tar.gz
  want=$(awk -v name="$archive" '$2 == name { print $1 }' ci/tools.sha256)
  [[ -n $want ]] || { echo "verify.sh: no SHA-256 for $archive in ci/tools.sha256" >&2; exit 1; }
  tools=${PINNED_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/grotz/tools}
  bin=$tools/tlala-$want # another version or hash never uses an older binary
  if [[ ! -x $bin ]]; then
    mkdir -p "$tools"
    tmp=$(mktemp -d "$tools/tlala.XXXXXX")
    # shellcheck disable=SC2064 # tmp is gone when the trap runs
    trap "rm -rf '$tmp'" EXIT
    curl --proto '=https' --tlsv1.2 -fsSL --retry 3 --retry-max-time 60 --connect-timeout 5 --max-time 60 \
      -o "$tmp/$archive" "https://github.com/tinkworks/tlala/releases/download/v$version/$archive" >&2 \
      || { echo "verify.sh: could not download $archive" >&2; exit 3; }
    got=$(sum "$tmp/$archive" | cut -d' ' -f1)
    [[ $got == "$want" ]] || { echo "verify.sh: $archive has SHA-256 $got, expected $want" >&2; exit 1; }
    tar -xzf "$tmp/$archive" -C "$tmp" tlala
    mv "$tmp/tlala" "$bin"
  fi
  echo "$bin"
}

# check_one SPEC CONFIG WANT: one line of a list. Says what came out, and fails if it isn't WANT.
check_one() {
  local spec=$1 config=$2 want=$3 out got status=0
  out=$("$tlala" check "docs/verification/$spec" --config "docs/verification/$config" --workers 2 2>&1 < /dev/null) || status=$?
  case $status in
    0) got=pass ;;
    11) got=deadlock ;;
    # "Error: Invariant NAME is violated." and "Error: Temporal property NAME is violated."
    12) got="invariant $(sed -n 's/^Error: Invariant \(.*\) is violated\.$/\1/p' <<< "$out")" ;;
    13) got="property $(sed -n 's/^Error: .*property \(.*\) is violated\.$/\1/p' <<< "$out")" ;;
    *) got="exit code $status" ;;
  esac
  if [[ $got != "$want" ]]; then
    printf '%s\n%s: %s, but the list says %s\n' "$out" "$config" "$got" "$want"
    return 1
  fi
  echo "$config: $got, as it must. $(grep 'distinct states' <<< "$out" || true)"
}

# check_all LIST...: the lists are as `tlala check-all` reads them, a command that 0.1.7 doesn't have yet.
# Several configs at a time, with two threads each, and no more threads than cores. What they say comes at
# the end, in the order of the list.
check_all() {
  local spec config want cores count=0 failed=0 i
  cores=$(getconf _NPROCESSORS_ONLN)
  results=$(mktemp -d)
  trap 'rm -rf "$results"' EXIT
  while IFS=$'\t' read -r spec config want _ || [[ -n $spec ]]; do
    [[ -n $spec && $spec != \#* ]] || continue
    while (($(jobs -rp | wc -l) * 2 + 2 > (cores > 2 ? cores : 2))); do sleep 0.05; done
    count=$((count + 1))
    { check_one "$spec" "$config" "$want" > "$results/$count" 2>&1 && touch "$results/$count.ok"; } &
  done < <(awk 1 "$@") # not cat: a list may lack its last newline
  wait
  for ((i = 1; i <= count; i++)); do
    cat "$results/$i"
    [[ -e $results/$i.ok ]] || failed=1
  done
  ((count > 0)) || { echo "verify.sh: nothing in $*" >&2; return 1; }
  return "$failed"
}

case ${1:-} in
  "" | all)
    tlala=$(tlala_bin)
    lists=(docs/verification/models.tsv docs/verification/models-slow.tsv)
    # A config that the lists forgot is an error: nothing would check it.
    forgotten=
    for config in docs/verification/*.cfg; do
      name=$(basename "$config")
      awk -F '\t' -v name="$name" '$1 != "" && $1 !~ /^#/ && $2 == name { found = 1 } END { exit !found }' "${lists[@]}" \
        || { echo "verify.sh: $name is in neither list" >&2; forgotten=yes; }
    done
    [[ -z $forgotten ]] || exit 1
    if [[ ${1:-} == all ]]; then check_all "${lists[@]}"; else check_all "${lists[0]}"; fi
    ;;
  tlala) tlala_bin ;;
  *)
    sed -n '2,9s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2
    exit 2
    ;;
esac
