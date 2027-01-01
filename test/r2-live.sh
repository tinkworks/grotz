#!/bin/bash
# Measures a real R2 bucket with the client that grotz uses (proxy/s3.go): PUT, HEAD and GET of 4 KB, 1 MB
# and 100 MB, one at a time, and whether the bucket checks x-amz-checksum-sha256. It works below the
# prefix test/ only, removes what it stored, and moves about 320 MB each way. Needs Docker. Latencies are
# those from where it runs: for the ones that count, run it in the region of the machine.
#
#   test/r2-live.sh FILE
#
# FILE has four lines, NAME=VALUE: R2_ENDPOINT, R2_BUCKET, R2_ACCESS_KEY_ID and R2_SECRET_ACCESS_KEY.
set -euo pipefail

[[ $# -eq 1 && -r $1 ]] || { echo "usage: test/r2-live.sh FILE" >&2; exit 2; }
# Read and not sourced, and given on through the environment: never on a command line, never printed.
while IFS='=' read -r name value || [[ -n $name ]]; do
  value=${value%$'\r'}
  value=${value#[\"\']}
  value=${value%[\"\']}
  case ${name#export } in
    R2_ENDPOINT) export R2_ENDPOINT=$value ;;
    R2_BUCKET) export R2_BUCKET=$value ;;
    R2_ACCESS_KEY_ID) export R2_ACCESS_KEY_ID=$value ;;
    R2_SECRET_ACCESS_KEY) export R2_SECRET_ACCESS_KEY=$value ;;
  esac
done < "$1"
for name in R2_ENDPOINT R2_BUCKET R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY; do
  [[ -n ${!name:-} ]] || { echo "r2-live: $name is missing in the file" >&2; exit 2; }
done

cd "$(dirname "$0")/.."
# The image that the Dockerfile builds the proxy with.
golang=$(sed -n 's/^FROM \(golang:[^ ]*\).*/\1/p' Dockerfile)
exec docker run --rm --init --volume "$PWD:/src:ro" --workdir /src --env GROTZ_R2_LIVE=yes \
  --env R2_ENDPOINT --env R2_BUCKET --env R2_ACCESS_KEY_ID --env R2_SECRET_ACCESS_KEY \
  "$golang" go test -count=1 -timeout 10m -run '^TestLiveBucket$' -v ./proxy
