# Build image for the Linux packages (used by `make docker-*`).
#
# AlmaLinux 9 is the oldest distribution we support, so linking here pins the
# binaries to glibc 2.34: they then run on EL9, Debian 12+, Ubuntu 22.04+ and
# current Fedora. Do not move this to a newer base without re-checking
# `make glibc-check` against the support matrix in the Makefile header.
FROM almalinux:9

ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92
ARG NFPM_VERSION=v2.49.0

# C toolchain plus the X11/OpenGL headers Fyne (GLFW) needs for cgo.
# (libXxf86vm-devel lives in the CRB repository on EL9.)
RUN dnf -y install --enablerepo=crb \
        gcc make binutils tar gzip ca-certificates \
        mesa-libGL-devel libX11-devel libXcursor-devel libXrandr-devel \
        libXinerama-devel libXi-devel libXxf86vm-devel \
    && dnf clean all

RUN set -eu; \
    case "$(uname -m)" in \
        x86_64)  goarch=amd64; sum="${GO_SHA256_AMD64}" ;; \
        aarch64) goarch=arm64; sum="${GO_SHA256_ARM64}" ;; \
        *) echo "unsupported build architecture: $(uname -m)" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${goarch}.tar.gz"; \
    echo "${sum}  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    rm -f /tmp/go.tgz

ENV PATH=/usr/local/go/bin:/usr/local/bin:$PATH \
    GOTOOLCHAIN=local

# nfpm is baked in (pinned, verified through the Go checksum database) so that
# packaging needs no network access and no entry in the project's go.mod.
RUN GOBIN=/usr/local/bin GOCACHE=/tmp/gocache GOMODCACHE=/tmp/gomod GOFLAGS=-modcacherw \
        go install "github.com/goreleaser/nfpm/v2/cmd/nfpm@${NFPM_VERSION}" \
    && rm -rf /tmp/gocache /tmp/gomod \
    && nfpm --version

WORKDIR /src
