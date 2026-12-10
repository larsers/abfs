# syntax=docker/dockerfile:1.27@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# The client tool set for CI nodes, all static, so that it runs in any build
# image whatever its libc: abfs (musl, the one tool with a cgo dependency), the
# mounters and helpers, the seven -no-cgo build hooks that `abfs setup` copies
# into each Soong top, procps-ng ps and psmisc fuser for the mount preflight
# and the unmount, and git-lfs for mounts with LFS enabled. The cacheman
# DaemonSet copies /opt/abfs/bin with `cp -a`, which keeps the file
# capabilities set here. The image also runs cacheman and the bootstrap Job.
#
# Build context: scripts/build-images.sh stages the ABFS tree in abfs/.

ARG GO_IMAGE=golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001
ARG BASE_IMAGE=debian:13.7-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2
# The upstream git-lfs release, not the Debian package, which lags behind the
# security fixes. The images are built for linux/amd64 only; another
# architecture needs its own checksum here. The checksum is the one in the
# release's signed sha256sums.asc.
ARG GIT_LFS_VERSION=3.8.1
ARG GIT_LFS_SHA256_AMD64=e72cf723a4a660438862282e8aecf3885fc8123e88bfcad534cf6b941a354b75
# The MIT license of git-lfs, which the release tarball does not carry.
ARG GIT_LFS_LICENSE_SHA256=4fae9062ab5cdd5fb15486b728534d8aded8b4ae9d84b6d66a956f5162c366b6

FROM ${BASE_IMAGE} AS lfs
ARG TARGETARCH
ARG GIT_LFS_VERSION
ARG GIT_LFS_SHA256_AMD64
ARG GIT_LFS_LICENSE_SHA256
RUN test "${TARGETARCH}" = amd64 || { echo "no git-lfs checksum for ${TARGETARCH}" >&2; exit 1; }
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
WORKDIR /lfs
RUN curl -fsSL -o git-lfs.tar.gz \
      "https://github.com/git-lfs/git-lfs/releases/download/v${GIT_LFS_VERSION}/git-lfs-linux-${TARGETARCH}-v${GIT_LFS_VERSION}.tar.gz" && \
    echo "${GIT_LFS_SHA256_AMD64}  git-lfs.tar.gz" | sha256sum -c - && \
    tar -xzf git-lfs.tar.gz --strip-components=1 "git-lfs-${GIT_LFS_VERSION}/git-lfs" && \
    install -D -o root -g root -m 0755 git-lfs /out/git-lfs && \
    curl -fsSL -o LICENSE.md \
      "https://raw.githubusercontent.com/git-lfs/git-lfs/v${GIT_LFS_VERSION}/LICENSE.md" && \
    echo "${GIT_LFS_LICENSE_SHA256}  LICENSE.md" | sha256sum -c - && \
    install -D -m 0644 LICENSE.md /out-doc/LICENSE.md

FROM ${GO_IMAGE} AS procs
# ps must accept -C and -o uname:32, which BusyBox ps does not. Debian's
# patches change Makefile.am, hence autoreconf; libtool links a program fully
# static only with -all-static.
RUN sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/debian.sources && \
    apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      musl-tools dpkg-dev autoconf automake libtool autopoint pkg-config gettext && \
    rm -rf /var/lib/apt/lists/*
WORKDIR /build
# The current trixie sources of procps and psmisc, not pinned, like the packages
# of the final stage. The source files go into the final image with the two
# GPL binaries built from them.
RUN apt-get update && apt-get source procps psmisc && rm -rf /var/lib/apt/lists/* && \
    mkdir -p /out-src && cp -a ./*.dsc ./*.tar.* /out-src/ && ls -l /out-src
RUN cd procps-* && autoreconf -fi && \
    ./configure CC=musl-gcc --disable-shared --enable-static --disable-nls \
      --without-ncurses --without-systemd --without-elogind \
      --disable-pidwait --disable-kill --disable-w --disable-modern-top && \
    make -j"$(nproc)" src/ps/pscommand LDFLAGS=-all-static && \
    install -D -m 0755 src/ps/pscommand /out/ps
# fuser links no terminal library; only pstree needs the one configure asks for.
RUN cd psmisc-* && autoreconf -fi && \
    ./configure CC=musl-gcc --disable-nls --disable-harden-flags ac_cv_lib_tinfo_tgetent=yes && \
    make -j"$(nproc)" src/fuser LDFLAGS=-static && \
    install -D -m 0755 src/fuser /out/fuser

FROM ${GO_IMAGE} AS build
ARG VERSION
RUN test -n "${VERSION}" || { echo "VERSION build argument is required" >&2; exit 1; }
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends musl-tools && \
    rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY abfs/ ./
RUN --mount=type=cache,target=/root/go/pkg/mod go mod download
# The maybe-copy-license step of the Makefile.
RUN cp LICENSE cmd/abfs/license/LICENSE
# abfs: the ldflags of the abfs-client target, linked static with musl as the
# cacheman-static target does.
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CC=musl-gcc CGO_ENABLED=1 go build -tags netgo,osusergo \
      -ldflags="-X github.com/google/abfs/shared/version.version=${VERSION}-client \
        -X github.com/google/abfs/shared/version.expiration= \
        -X github.com/google/abfs/shared/instance.forceFlavor=abfs.client \
        -linkmode external -extldflags '-static' -s -w" \
      -o /out/abfs cmd/abfs/abfs.go
# Their Makefile targets use plain go install, which links net through cgo
# when gcc is present.
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    vl="-X github.com/google/abfs/shared/version.version=${VERSION} \
      -X github.com/google/abfs/shared/remote/servers/gcp.version=${VERSION}" && \
    for tool in casfs-mounter casfuse-mounter abfs-resources; do \
      CGO_ENABLED=0 go build -ldflags="${vl}" -o "/out/${tool}" "cmd/${tool}/${tool}.go" || exit 1; \
    done
# The seven build hooks, by their Makefile targets.
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    VERSION="${VERSION}" make VERSION="${VERSION}" DESTDIR=/out \
      abfs-wrap-no-cgo abfsbox-no-cgo ninjago-no-cgo abfs-cmd-map-no-cgo \
      abfs-bazel-daemon-no-cgo rbetap-no-cgo tap-no-cgo
COPY --from=procs /out/ps /out/fuser /out/
COPY --from=lfs /out/git-lfs /out/
# Fail unless every file is static: no INTERP program header.
RUN for f in /out/*; do \
      readelf -l "$f" >/dev/null || { echo "$f: not an ELF file" >&2; exit 1; }; \
      if readelf -l "$f" | grep -q INTERP; then echo "$f: dynamically linked" >&2; exit 1; fi; \
    done && ls -l /out

FROM ${BASE_IMAGE}
ARG VERSION
# The Debian packages are not pinned: the archive keeps only the current
# versions, so a rebuild takes those. The image digest in the chart values pins
# what runs.
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      bash ca-certificates git libcap2-bin && \
    rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /opt/abfs/bin/
COPY --from=procs /out-src/ /usr/share/abfs/source/
COPY --from=lfs /out-doc/LICENSE.md /usr/share/doc/git-lfs/LICENSE.md
# The capabilities of the Makefile targets.
RUN setcap CAP_SYS_ADMIN,CAP_SYS_MODULE+ep /opt/abfs/bin/casfs-mounter && \
    setcap CAP_SYS_RESOURCE+ep /opt/abfs/bin/casfuse-mounter && \
    setcap cap_dac_override,cap_syslog+ep /opt/abfs/bin/abfs-resources && \
    getcap /opt/abfs/bin/casfs-mounter /opt/abfs/bin/casfuse-mounter /opt/abfs/bin/abfs-resources
ENV PATH=/opt/abfs/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
LABEL org.opencontainers.image.version="${VERSION}"
