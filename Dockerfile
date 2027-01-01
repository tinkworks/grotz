# Everything is pinned: images by digest, packages by snapshot.
FROM golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS tools
WORKDIR /src
COPY go.mod ./
COPY netns netns
COPY proxy proxy
COPY sandbox sandbox
# `no` leaves the checks out: only for CI's jobs that test the image, as one job there runs them for all (ci.yml).
ARG GO_CHECKS=yes
RUN [ "$GO_CHECKS" = no ] || { CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./...; }
# Static: see sandbox/main.go.
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/ ./proxy ./sandbox

# The server and the worker, built from the 2.18.1 source with buildfarm/patches: a full cache whose
# every file is in use fails the action with RESOURCE_EXHAUSTED after a time, instead of waiting for room
# forever (#18), and the server never stops reading an upload because it missed that the worker is ready
# for more (#76). A full cache doesn't delete a file that was stored again, and logs why an input is missing.
# What an action names must stay in its own directory: the server refuses it otherwise, and the worker again
# before it creates it; a kept cache is believed only as far as the worker listed it when it stopped (#70).
# An upload that ends before its digest's size, or whose write was cancelled inside, is answered with an
# error, where the client waited until its timeout (#87).
# buildfarm/build.sh pins the source, Bazel and the jars. It runs on the machine that
# builds the image and cross-compiles the jars' native library, so that an amd64 image builds on an ARM
# Mac too.
FROM --platform=$BUILDPLATFORM bazelbuild/buildfarm-worker:2.19.1@sha256:df2ab65b09747f5d2b54fd1fd3390506dab523cc1f4d9b8ddaef7b9a63b27df0 AS jars-tools
RUN apt-get update --snapshot 20261212T000000Z \
  && apt-get install --snapshot 20261212T000000Z --yes --no-install-recommends ca-certificates curl \
  && rm -rf /var/lib/apt/lists/*

FROM jars-tools AS jars
ARG TARGETARCH
COPY buildfarm /buildfarm
RUN /buildfarm/build.sh --arch "$TARGETARCH" /out

# Valkey, the BSD-licensed fork of Redis. Built on Debian 13, but it needs no glibc newer than Ubuntu
# 24.04's: the check below fails the build if a later release does.
FROM valkey/valkey:9.2.2-trixie@sha256:1789cb9924bde095461d6d1f4543deefa5929aaff7808a86f4b8f0f275a60b91 AS valkey

# For tests and builds that run git, curl, zip, unzip or zstd (rules_android calls unzip). The snapshot pins them: Ubuntu's package list as it was at that moment.
# A stage of its own, so that CI can download them once for all its images (ci.yml): the snapshot's server can take minutes.
FROM bazelbuild/buildfarm-worker:2.19.1@sha256:df2ab65b09747f5d2b54fd1fd3390506dab523cc1f4d9b8ddaef7b9a63b27df0 AS packages
RUN apt-get update --snapshot 20261212T000000Z \
  && apt-get install --snapshot 20261212T000000Z --yes --no-install-recommends --download-only curl git unzip zip zstd \
  && mkdir /out && cp /var/cache/apt/archives/*.deb /out

# Ubuntu 24.04 with GCC 13, JDK 21 and the worker. Actions use what is installed here.
FROM bazelbuild/buildfarm-worker:2.19.1@sha256:df2ab65b09747f5d2b54fd1fd3390506dab523cc1f4d9b8ddaef7b9a63b27df0
RUN --mount=type=bind,from=packages,source=/out,target=/packages dpkg --install /packages/*.deb
# Fixed numbers: the files on the volume outlive the image.
RUN useradd --uid 2001 --user-group --no-create-home --shell /usr/sbin/nologin redis \
  && useradd --uid 2002 --user-group --no-create-home --shell /usr/sbin/nologin buildfarm \
  && useradd --uid 2003 --user-group --no-create-home --shell /usr/sbin/nologin keycheck \
  && useradd --uid 2004 --user-group --no-create-home --shell /usr/sbin/nologin action \
  && useradd --uid 2005 --user-group --no-create-home --shell /usr/sbin/nologin history \
  && useradd --uid 2006 --user-group --no-create-home --shell /usr/sbin/nologin results \
  && useradd --uid 2007 --user-group --no-create-home --shell /usr/sbin/nologin store \
  && useradd --uid 2008 --user-group --no-create-home --shell /usr/sbin/nologin delegate
COPY --from=jars /out/buildfarm-server_deploy.jar /opt/buildfarm-server.jar
COPY --from=jars /out/buildfarm-shard-worker_deploy.jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar
COPY --from=valkey /usr/local/bin/valkey-server /usr/local/bin/valkey-cli /usr/local/bin/
RUN ! ldd -r /usr/local/bin/valkey-server /usr/local/bin/valkey-cli 2>&1 | grep -E 'not found|undefined symbol'
COPY --from=tools /out/proxy /usr/local/bin/proxy
COPY --from=tools --chown=root:buildfarm --chmod=4750 /out/sandbox /usr/local/bin/sandbox
COPY buildfarm.yml /etc/buildfarm.yml
COPY buildfarm-executor.yml.in /etc/buildfarm-executor.yml.in
COPY buildfarm-logging.properties.in /etc/buildfarm-logging.properties.in
RUN for name in server worker; do sed "s|@NAME@|$name|" /etc/buildfarm-logging.properties.in > "/etc/$name-logging.properties"; done
COPY --chmod=755 start.sh /usr/local/bin/start
COPY --chmod=755 start-executor.sh /usr/local/bin/start-executor
COPY --chmod=755 entrypoint.sh /usr/local/bin/entrypoint
# Names all that can change a result: the installed packages, Buildfarm, its settings and the sandbox.
# start.sh empties the cache when it changes.
RUN sha256sum /var/lib/dpkg/status /app/build_buildfarm/*worker_deploy.jar /opt/buildfarm-server.jar \
  /etc/buildfarm.yml /usr/local/bin/sandbox > /etc/image-id
ENV IDLE_MINUTES=10
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/entrypoint"]
CMD []
