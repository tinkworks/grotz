#!/bin/bash
# Uploads that go wrong, each of which must get an answer (#87). Buildfarm 2.18.1 never answers an upload
# that ends before the size its digest names. Bazel sends that when a file gets shorter after Bazel has
# computed its digest: it then waits for --remote_timeout, reads the file again and sends the same, up to
# 6 times. And once it has refused an upload for its digest, it answers OK to the next try under the same
# name that starts at the end, though nothing is stored (#110). Of several streams that resume one upload, it
# answers one. Then uploads that must still work: of one digest at once, some of them cut off, and big ones
# cut off midway and resumed. Needs curl, GROTZ_KEY and a container that runs the image.
#
#   GROTZ_KEY=... test/stuck.sh grpc://localhost:8080
set -euo pipefail

base="http://${1#grpc://}"
# Seconds for an answer. Each comes in far less than one; without the patch, in an hour.
limit=10
unit=16384 # Buildfarm passes an upload on to its cache in pieces of this size, and so resumes at one
tmp=$(mktemp -d)
cleanup() {
  # shellcheck disable=SC2046 # one argument for each job
  kill $(jobs -p) 2> /dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT
fail() {
  echo "FAILED: $*" >&2
  exit 1
}

byte() { printf '%b' "\\x$(printf '%02x' "$1")"; }
varint() {
  local value=$1
  while ((value > 127)); do
    byte $((value & 127 | 128))
    value=$((value >> 7))
  done
  byte "$value"
}
size() { wc -c < "$1" | tr -d ' '; }
# framed FILE: a gRPC message, not compressed, with its length in front.
framed() {
  local length shift
  length=$(size "$1")
  byte 0
  for shift in 24 16 8 0; do byte $((length >> shift & 255)); done
  cat "$1"
}
# requests NAME FILE OFFSET: the WriteRequests that upload FILE from OFFSET, a multiple of $unit, in pieces
# of $pieces units. As Bazel does, only the first has resource_name (field 1), and the last has
# finish_write (3), whatever size NAME says, unless $finish is false. The others are write_offset (2) and
# data (10). From the end of FILE, it is one request without data.
pieces=1
finish=true
requests() {
  local name=$1 file=$2 offset=$3 end part message
  end=$(size "$file")
  part=$(mktemp "$tmp/part.XXXXXX")
  message=$(mktemp "$tmp/message.XXXXXX")
  if ((offset == end)); then
    { byte 10 && varint ${#name} && printf '%s' "$name" && byte 16 && varint "$offset" && byte 24 && byte 1; } > "$message"
    framed "$message"
  fi
  while ((offset < end)); do
    dd if="$file" of="$part" bs=$unit skip=$((offset / unit)) count=$pieces 2> /dev/null
    {
      if [[ -n $name ]]; then byte 10 && varint ${#name} && printf '%s' "$name"; fi
      byte 16 && varint "$offset"
      if $finish && ((offset + $(size "$part") == end)); then byte 24 && byte 1; fi
      byte 82 && varint "$(size "$part")" && cat "$part"
    } > "$message"
    framed "$message"
    name=
    offset=$((offset + $(size "$part")))
  done
}
# name FILE [SIZE]: a new resource name for an upload of FILE, whose digest says SIZE.
name() {
  local id
  id=$(openssl rand -hex 16)
  echo "uploads/${id:0:8}-${id:8:4}-${id:12:4}-${id:16:4}-${id:20}/blobs/$(sha256sum "$1" | cut -d' ' -f1)/${2:-$(size "$1")}"
}
# call METHOD REQUESTS ANSWER [CURL_OPTION...]: the answer into ANSWER, its headers and trailers into
# ANSWER.status. REQUESTS can be -: they are then sent as they come in, until that ends.
call() {
  local method=$1 answer=$3 body=(--data-binary "@$2")
  if [[ $2 == - ]]; then body=(-X POST -T -); fi
  shift 3
  curl -sS --http2-prior-knowledge --max-time "$limit" -H "x-grotz-key: $GROTZ_KEY" \
    -H 'content-type: application/grpc' -H 'te: trailers' -H 'x-grotz-client: tinkworks/grotz/stuck-test' \
    "${body[@]}" -D "$answer.status" -o "$answer" "$@" \
    "$base/google.bytestream.ByteStream/$method"
}
status() { tr -d '\r' < "$1.status" | sed -n 's/^grpc-status: //p'; }
# upload WHAT STATUS NAME FILE OFFSET: must end with that gRPC status, in time.
upload() {
  local what=$1 want=$2 files
  files=$(mktemp -d "$tmp/upload.XXXXXX")
  requests "$3" "$4" "$5" > "$files/requests"
  call Write "$files/requests" "$files/answer" 2> "$files/error" || fail "$what: no answer: $(cat "$files/error")"
  [[ $(status "$files/answer") == "$want" ]] ||
    fail "$what: status $(status "$files/answer"), not $want: $(grep -i '^grpc-message' "$files/answer.status" || true)"
}
# committed NAME: how much of it Buildfarm has (QueryWriteStatus), or "complete".
committed() {
  local bytes value=0 shift=0 i
  { byte 10 && varint ${#1} && printf '%s' "$1"; } > "$tmp/query"
  framed "$tmp/query" > "$tmp/query.requests"
  call QueryWriteStatus "$tmp/query.requests" "$tmp/query.answer" || fail "no answer to QueryWriteStatus"
  [[ $(status "$tmp/query.answer") == 0 ]] || fail "QueryWriteStatus: status $(status "$tmp/query.answer")"
  # committed_size (1) and complete (2), after 5 bytes of length. A zero isn't sent.
  read -r -a bytes <<< "$(od -An -v -tu1 "$tmp/query.answer" | tr '\n' ' ')"
  [[ " ${bytes[*]:5} " == *" 16 1 " ]] && { echo complete; return; }
  if [[ ${bytes[5]:-} == 8 ]]; then
    for ((i = 6; i < ${#bytes[@]}; i++)); do
      value=$((value | (bytes[i] & 127) << shift))
      shift=$((shift + 7))
      if ((bytes[i] < 128)); then break; fi
    done
  fi
  echo "$value"
}

invalid=3 # INVALID_ARGUMENT, which Bazel doesn't try again
aborted=10 # ABORTED, which it does, after QueryWriteStatus has said from where

# A file that got shorter: with less than one piece, and with more, as in the records of #87. There the
# first piece was kept, and each retry sent the rest and waited again.
head -c 20000 /dev/urandom > "$tmp/whole"
for length in 3000 19758; do
  head -c "$length" "$tmp/whole" > "$tmp/short"
  name=$(name "$tmp/whole")
  upload "$length of 20000 bytes" $invalid "$name" "$tmp/short" 0
done
# As Bazel tries again: from what Buildfarm has kept of it, which can be nothing.
offset=$(committed "$name")
upload "the rest of them again, from $offset" $invalid "$name" "$tmp/short" "$offset"
# The same with --remote_cache_compression: a zstd frame with its size (less 256), then one raw block, the
# last, with its size, times 8, and the bytes.
frame() {
  byte 40 && byte 181 && byte 47 && byte 253 && byte 96
  byte $(($1 - 256 & 255)) && byte $(($1 - 256 >> 8))
  byte $(($1 << 3 & 255 | 1)) && byte $(($1 >> 5 & 255)) && byte $(($1 >> 13))
  head -c "$1" "$tmp/whole"
}
for length in 19758 20000; do
  frame "$length" > "$tmp/frame"
  name=$(name "$tmp/whole")
  want=$([[ $length == 20000 ]] && echo 0 || echo $invalid)
  upload "$length of 20000 bytes, compressed" "$want" "${name/blobs/compressed-blobs/zstd}" "$tmp/frame" 0
done
# A stream that ends without finish_write: nothing more can come, so it is the same.
head -c 20000 /dev/urandom > "$tmp/whole" # the one before is stored now
finish=false
for length in 3000 19758 20000; do
  head -c "$length" "$tmp/whole" > "$tmp/short"
  name=$(name "$tmp/whole")
  want=$([[ $length == 20000 ]] && echo 0 || echo $invalid)
  upload "$length of 20000 bytes, without finish_write" "$want" "$name" "$tmp/short" 0
done
[[ $(committed "$name") == complete ]] || fail "all bytes without finish_write were answered but aren't there"
finish=true
echo "ok: an upload that ends short is refused at once"

# A file that changed and kept its size is refused for its digest. Nothing of it is kept: whatever comes next
# under its name can't be OK before the blob is stored, and starts again from 0.
head -c 20000 /dev/urandom > "$tmp/whole" # the one before is stored now
# change: $tmp/whole with another last byte into $tmp/changed.
change() {
  local last=$(($(size "$tmp/whole") - 1))
  { head -c "$last" "$tmp/whole" && printf '\n'; } > "$tmp/changed"
  if cmp -s "$tmp/whole" "$tmp/changed"; then printf 'x' | dd of="$tmp/changed" bs=1 seek="$last" conv=notrunc 2> /dev/null; fi
}
change
for offset in 20000 $unit; do
  name=$(name "$tmp/whole")
  upload "other bytes than the digest's" $invalid "$name" "$tmp/changed" 0
  upload "a refused upload, resumed at $offset" $aborted "$name" "$tmp/whole" "$offset"
  kept=$(committed "$name")
  [[ $kept == 0 ]] || fail "a refused upload, resumed at $offset: $kept is kept of it, not 0"
done
upload "the right bytes under the name of a refused upload" 0 "$name" "$tmp/whole" 0
[[ $(committed "$name") == complete ]] || fail "the right bytes were answered but aren't there"
echo "ok: a refused upload is never OK until its blob is stored"

# Three streams resume an upload whose first stream is still open. They wait for its end, and then each must
# get its own answer: the first is refused, and they start again, or the blob is stored, and that is OK for all.
head -c 60000 /dev/urandom > "$tmp/whole"
change
mkfifo "$tmp/pipe"
for sent in changed whole; do
  name=$(name "$tmp/whole")
  requests "$name" "$tmp/$sent" 0 > "$tmp/requests"
  call Write - "$tmp/first" < "$tmp/pipe" 2> "$tmp/first.error" &
  first=$!
  exec 3> "$tmp/pipe"
  part=$((2 * unit + 300)) # two requests and some of the third
  head -c $part "$tmp/requests" >&3
  deadline=$((SECONDS + limit))
  until [[ $(committed "$name") == $((2 * unit)) ]]; do
    ((SECONDS < deadline)) || fail "the first stream's bytes didn't arrive"
    sleep 0.1
  done
  want=$([[ $sent == whole ]] && echo 0 || echo $aborted)
  streams=()
  for i in 1 2 3; do
    upload "stream $i that resumed an upload ($sent bytes)" "$want" "$name" "$tmp/whole" $((2 * unit)) 3>&- &
    streams+=($!)
  done
  sleep 1 # until all of them wait
  tail -c +$((part + 1)) "$tmp/requests" >&3
  exec 3>&-
  wait "$first" || fail "the first stream ($sent bytes): no answer: $(cat "$tmp/first.error")"
  want=$([[ $sent == whole ]] && echo 0 || echo $invalid)
  [[ $(status "$tmp/first") == "$want" ]] || fail "the first stream ($sent bytes): status $(status "$tmp/first"), not $want"
  for pid in "${streams[@]}"; do wait "$pid" || fail "a stream that resumed an upload while another had it"; done
  want=$([[ $sent == whole ]] && echo complete || echo 0)
  kept=$(committed "$name")
  [[ $kept == "$want" ]] || fail "after the streams of one upload ($sent bytes): $kept is kept of it, not $want"
done
echo "ok: every stream of one upload is answered"

# One digest at once, under names of their own. Every other one is cut off after a moment.
pieces=64
head -c 20000000 /dev/urandom > "$tmp/same"
uploads=()
for i in {1..8}; do
  if ((i % 2)); then
    upload "upload $i of the same digest" 0 "$(name "$tmp/same")" "$tmp/same" 0 &
    uploads+=($!)
  else
    requests "$(name "$tmp/same")" "$tmp/same" 0 > "$tmp/cut.$i"
    call Write "$tmp/cut.$i" "$tmp/cut.$i.answer" --limit-rate 10M --max-time "0.$i" 2> /dev/null &
  fi
done
for pid in "${uploads[@]}"; do wait "$pid" || fail "an upload of a digest that others uploaded too"; done
wait
echo "ok: uploads of one digest at once, some cut off"

# Big ones cut off midway, then resumed under their names, as Bazel does.
big() {
  local file=$tmp/big.$1 name offset
  tmp=$(mktemp -d "$tmp/big.XXXXXX") # committed writes files there
  head -c $((40000000 + $1)) /dev/urandom > "$file"
  name=$(name "$file")
  requests "$name" "$file" 0 > "$tmp/requests"
  if call Write "$tmp/requests" "$tmp/answer" --limit-rate 20M --max-time 1 2> /dev/null; then
    fail "big upload $1 wasn't cut off, so nothing was tested"
  fi
  offset=$(committed "$name")
  [[ $offset != 0 && $offset != complete ]] || fail "big upload $1 was not cut off midway: $offset"
  # Buildfarm can still store what had arrived. An offset that it has passed is an error that Bazel tries
  # again, so wait until it stands.
  until [[ $(sleep 1 && committed "$name") == "$offset" ]]; do offset=$(committed "$name"); done
  upload "big upload $1, resumed at $offset" 0 "$name" "$file" "$offset"
  [[ $(committed "$name") == complete ]] || fail "big upload $1 was answered but isn't there"
}
uploads=()
for i in 1 2 3 4; do
  big "$i" &
  uploads+=($!)
done
for pid in "${uploads[@]}"; do wait "$pid" || fail "a big upload that was cut off and resumed"; done
echo "ok: big uploads cut off midway and resumed"
echo "PASSED"
