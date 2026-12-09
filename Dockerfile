# syntax=docker/dockerfile:1
# ---- Go build ------------------------------------------------------------
FROM golang:1.27-alpine AS builder
WORKDIR /app
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
# .dockerignore excludes .git, so Go cannot stamp the revision itself: the build
# identity has to be passed in (CI's go-container job supplies VERSION, the
# release tag or else the short commit, and COMMIT). Only a version tag is kept
# as the version; anything else builds as "dev", shown with COMMIT. Unset, the
# binary reports "dev" with no commit.
ARG VERSION=dev
ARG COMMIT=""
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    case "$VERSION" in v[0-9]*) ;; *) VERSION=dev ;; esac; \
    CGO_ENABLED=0 go build -tags "grammar_subset,grammar_subset_python,grammar_subset_rust" -trimpath \
      -ldflags="-s -w -X github.com/mittwald/cli-kit/buildinfo.Version=${VERSION} -X github.com/mittwald/cli-kit/buildinfo.Commit=${COMMIT}" -o /nickpit ./cmd/nickpit

# ---- Stage git + its shared libs (bookworm, matches base-debian12) -------
FROM debian:12-slim AS gitpkg
# Keep apt's downloaded .debs and package lists in BuildKit cache mounts so a
# cache miss on this stage doesn't re-download on every build. Debian's default
# docker-clean hook purges the cache after install, so disable it first.
RUN rm -f /etc/apt/apt.conf.d/docker-clean \
 && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates
# Collect git, its core helpers (git-remote-https is needed for HTTPS clone),
# and every transitive .so into /bundle, preserving absolute paths (cp --parents)
# so arch-specific lib dirs (x86_64/aarch64/arm-linux-gnueabihf) land correctly
# per build platform under buildx/QEMU.
RUN set -eu; mkdir -p /bundle; \
    cp --parents /usr/bin/git /bundle; \
    cp --parents -r /usr/lib/git-core /bundle; \
    for f in /usr/bin/git $(find /usr/lib/git-core -type f); do \
        ldd "$f" 2>/dev/null | awk '/=>/{print $3} /ld-linux/{print $1}'; \
    done | sort -u | while read -r lib; do \
        [ -e "$lib" ] && cp --parents "$lib" /bundle || true; \
    done; \
    cp --parents -r /usr/share/git-core /bundle 2>/dev/null || true; \
    install -d -m 1777 /bundle/work

# ---- Runtime: distroless base, rootless (nonroot = UID 65532) ------------
# base-debian12 (not static) is required because the bundled git needs glibc and
# shared libraries. It provides ca-certificates, /etc/passwd with a nonroot user,
# HOME=/home/nonroot, tzdata, and /tmp at mode 1777 (writable by any UID).
FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=gitpkg /bundle/ /
COPY --from=builder /nickpit /usr/local/bin/nickpit
# git CLI is back, so a host-mounted repo owned by a different UID would trip
# git's "dubious ownership" guard. Inject safe.directory=* via env (git >= 2.31),
# HOME-/UID-independent; the Go code does not scrub env, so every git call sees it.
ENV GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0=safe.directory \
    GIT_CONFIG_VALUE_0=* \
    GIT_EXEC_PATH=/usr/lib/git-core
# Webhook daemon default port (nickpit gitlab serve --listen :8080).
EXPOSE 8080
# /work ships from the bundle at mode 1777 (world-writable + sticky, like /tmp).
# WORKDIR would otherwise auto-create it as root:root 0755, blocking the default
# nonroot user (and any `--user <uid>`) from writing it when no volume is mounted.
# A `-v host:/work` mount shadows it with host ownership.
WORKDIR /work
ENTRYPOINT ["/usr/local/bin/nickpit"]
