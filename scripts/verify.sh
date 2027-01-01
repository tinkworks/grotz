#!/bin/bash
# Checks the TLA+ specs in docs/verification/ with tlala (docs/verification.md).
#
#   scripts/verify.sh          every config of docs/verification/models.tsv, those that must fail too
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

# check_all: the list is as `tlala check-all` reads it, a command that 0.1.7 doesn't have yet. Once the
# pinned version has it, it can do this.
check_all() {
  local spec config want out got status failed=0 count=0
  while IFS=$'\t' read -r spec config want _; do
    [[ -n $spec && $spec != \#* ]] || continue
    count=$((count + 1))
    status=0
    out=$("$tlala" check "docs/verification/$spec" --config "docs/verification/$config" 2>&1 < /dev/null) || status=$?
    case $status in
      0) got=pass ;;
      11) got=deadlock ;;
      # "Error: Invariant NAME is violated." and "Error: Temporal property NAME is violated."
      12) got="invariant $(sed -n 's/^Error: Invariant \(.*\) is violated\.$/\1/p' <<< "$out")" ;;
      13) got="property $(sed -n 's/^Error: .*property \(.*\) is violated\.$/\1/p' <<< "$out")" ;;
      *) got="exit code $status" ;;
    esac
    if [[ $got == "$want" ]]; then
      echo "$config: $got, as it must. $(grep 'distinct states' <<< "$out" || true)"
    else
      failed=1
      printf '%s\n%s: %s, but the list says %s\n' "$out" "$config" "$got" "$want" >&2
    fi
  done < "$list"
  ((count > 0)) || { echo "verify.sh: nothing in $list" >&2; return 1; }
  return "$failed"
}

case ${1:-} in
  "")
    tlala=$(tlala_bin)
    list=docs/verification/models.tsv
    # A config that the list forgot is an error: nothing would check it.
    forgotten=
    for config in docs/verification/*.cfg; do
      name=$(basename "$config")
      awk -F '\t' -v name="$name" '$2 == name { found = 1 } END { exit !found }' "$list" \
        || { echo "verify.sh: $name is not in $list" >&2; forgotten=yes; }
    done
    [[ -z $forgotten ]] || exit 1
    check_all
    ;;
  tlala) tlala_bin ;;
  *)
    sed -n '2,8s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2
    exit 2
    ;;
esac
