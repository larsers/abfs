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

# The git-pusher: abfs from the abfs-pusher target, and git and git-lfs, which
# the pusher runs for its fetches (git-lfs only for pools with lfs: true).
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

FROM ${GO_IMAGE} AS build
ARG VERSION
RUN test -n "${VERSION}" || { echo "VERSION build argument is required" >&2; exit 1; }
WORKDIR /src
COPY abfs/ ./
RUN --mount=type=cache,target=/root/go/pkg/mod go mod download
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    VERSION="${VERSION}" make VERSION="${VERSION}" DESTDIR=/out abfs-pusher

FROM ${BASE_IMAGE}
ARG VERSION
# The Debian packages are not pinned: the archive keeps only the current
# versions, so a rebuild takes those. The image digest in the chart values pins
# what runs.
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates git && \
    rm -rf /var/lib/apt/lists/*
COPY --from=build /out/abfs /usr/local/bin/abfs
COPY --from=lfs /out/git-lfs /usr/local/bin/git-lfs
COPY --from=lfs /out-doc/LICENSE.md /usr/share/doc/git-lfs/LICENSE.md
LABEL org.opencontainers.image.version="${VERSION}"
