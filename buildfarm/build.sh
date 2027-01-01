#!/bin/bash
# Builds Buildfarm's server and worker jars from the 2.18.1 source with the patches in
# buildfarm/patches, and checks them against buildfarm/jars-ARCH.sha256. The jars hold a native library
# (BLAKE3's), so they are built for one architecture; Buildfarm's own C toolchain (zig) cross-compiles,
# and the jars are the same on either kind of machine. The Dockerfile's jars stage runs it; it needs
# Linux, curl and patch, as that stage has.
#
#   buildfarm/build.sh [--arch amd64|arm64] OUT_DIR   # the jars into OUT_DIR; the machine's by default
#   buildfarm/build.sh --test ... OUT_DIR             # and first the tests of the code the patches change
#   buildfarm/build.sh --pin ... OUT_DIR              # write the jars' checksums into jars-ARCH.sha256
set -euo pipefail

case $(uname -m) in
  x86_64) host=amd64 ;;
  aarch64 | arm64) host=arm64 ;;
  *) echo "no Bazel for $(uname -m)" >&2; exit 1 ;;
esac
arch=$host
test=false
pin=false
while [[ $# -gt 1 ]]; do
  case $1 in
    --arch) arch=$2; shift ;;
    --test) test=true ;;
    --pin) pin=true ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
  shift
done
out=${1:?usage: buildfarm/build.sh [--arch amd64|arm64] [--test] [--pin] OUT_DIR}
[[ $arch == amd64 || $arch == arm64 ]] || { echo "no jars for $arch" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
# The worker image's JVM settings are for the worker, not for Bazel.
unset JAVA_TOOL_OPTIONS

# The source by its tag, and the checksum of GitHub's archive of it. GitHub makes that archive on
# request; if it ever changes its bytes (it did once, in 2023, and went back), the check below fails
# the build and nothing else: compare the archive with the tag's commit, 42e81b7, and pin it again.
version=2.18.1
source_sha256=036c3af2c84053dc9672286c220d37fc0ca803fd95ba4093ade2c3c0ac397fc8
# The Bazel of 2.18.1's .bazelversion, for this machine.
bazel_version=9.3.0
case $host in
  amd64) bazel_file=linux-x86_64 bazel_sha256=d302d22ed77ee5658b87857249baa579db84300ecebe0a1e9a357b5b20f80eb8 ;;
  arm64) bazel_file=linux-arm64 bazel_sha256=615cc2509819047e4930fe6643c5f01ebd705ccadf75e8f0b85f9b83cc6a6ca0 ;;
esac

work=$(mktemp -d)
cleanup() {
  if [[ -x $work/bazel && -d $work/src ]]; then
    (cd "$work/src" && "$work/bazel" --output_user_root="$work/root" shutdown) > /dev/null 2>&1 || true
  fi
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

curl -fsSLo "$work/src.tar.gz" \
  "https://github.com/bazelbuild/bazel-buildfarm/archive/refs/tags/$version.tar.gz"
echo "$source_sha256  $work/src.tar.gz" | sha256sum --check --quiet
curl -fsSLo "$work/bazel" \
  "https://github.com/bazelbuild/bazel/releases/download/$bazel_version/bazel-$bazel_version-$bazel_file"
echo "$bazel_sha256  $work/bazel" | sha256sum --check --quiet
chmod +x "$work/bazel"

mkdir "$work/src"
tar -xzf "$work/src.tar.gz" -C "$work/src" --strip-components=1
shopt -s nullglob
for patch in "$here"/patches/*.patch; do
  patch --directory="$work/src" --strip=1 --forward --batch --quiet < "$patch"
done

cd "$work/src"
# A bound on memory: Bazel's server and at most two Java compilers at once.
bazel=("$work/bazel" --output_user_root="$work/root" --host_jvm_args=-Xmx1g)
# GitHub can take longer to start sending an archive than Bazel waits by default.
flags=(--jobs=4 --worker_max_instances=2 --local_resources=memory=2048 --http_timeout_scaling=6
  --noshow_progress --color=no)
jars=(buildfarm-server_deploy.jar buildfarm-shard-worker_deploy.jar)
if $test; then
  "${bazel[@]}" test "${flags[@]}" --test_output=errors \
    //src/test/java/build/buildfarm/cas:tests \
    //src/test/java/build/buildfarm/common:tests \
    //src/test/java/build/buildfarm/common/services:tests \
    //src/test/java/build/buildfarm/instance/server:tests \
    //src/test/java/build/buildfarm/worker:tests \
    //src/test/java/build/buildfarm/worker/shard:tests
fi
"${bazel[@]}" build "${flags[@]}" --platforms="@zig_sdk//platform:linux_$arch" \
  "${jars[@]/#///src/main/java/build/buildfarm:}"
mkdir -p "$out"
for jar in "${jars[@]}"; do
  cp "bazel-bin/src/main/java/build/buildfarm/$jar" "$out/"
  chmod 0444 "$out/$jar"
done

cd "$out"
pinned=$here/jars-$arch.sha256
if $pin; then
  sha256sum "${jars[@]}" > "$pinned"
  cat "$pinned"
elif ! sha256sum --check --quiet "$pinned"; then
  sha256sum "${jars[@]}" >&2
  echo "the jars are not the ones buildfarm/jars-$arch.sha256 names: a change to the source, the patches or the build" >&2
  exit 1
fi
