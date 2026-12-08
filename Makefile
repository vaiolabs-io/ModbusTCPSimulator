# Modbus TCP Simulator - Linux build and packaging (.deb / .rpm)
#
# Two ways to run every target:
#
#   native      make build | test | deb | rpm | packages
#               Uses the Go toolchain, C compiler and X11/OpenGL headers of
#               this machine. How old a glibc the result still runs on then
#               depends on this machine (`make glibc-check` prints it), so
#               use it for development and quick checks.
#               Ubuntu 24.04 / Debian build dependencies:
#                 sudo apt-get install -y gcc make pkg-config libgl1-mesa-dev \
#                   libx11-dev libxcursor-dev libxrandr-dev libxinerama-dev \
#                   libxi-dev libxxf86vm-dev
#
#   container   make docker-build | docker-test | docker-deb | docker-rpm |
#               docker-packages
#               Runs the same target inside the image from packaging/Dockerfile
#               (AlmaLinux 9, glibc 2.34, pinned Go and nfpm). Only Docker is
#               needed on the host; files are written as the invoking user.
#
#   >>> CI and releases: use `make docker-packages VERSION=<tag>`. <<<
#   The packages it produces install on Debian 12+, Ubuntu 22.04+, Fedora and
#   RHEL/Rocky/Alma 9+ (glibc >= 2.34, guaranteed by the build image). A
#   native `make packages` on ubuntu-24.04 also works (apt list above, no
#   Docker involved), but its glibc floor is whatever that toolchain happens
#   to produce; the packages always declare the floor that was measured.
#
# Results:
#   bin/modbus-tcp-simulator                           GUI (./cmd/fynehmi)
#   bin/modbus-tcp-mockserver                          CLI (./cmd/mockserver)
#   dist/modbus-tcp-simulator_<version>_<debarch>.deb
#   dist/modbus-tcp-simulator-<version>-1.<rpmarch>.rpm
#
# Variables (command line or environment):
#   VERSION   package version, with or without a leading "v". Default: the
#             latest git tag (`git describe --tags`), or 0.0.0 without tags.
#   DOCKER    container CLI, e.g. DOCKER="docker --context default" or podman.
#   NFPM      nfpm command. Default: `nfpm` when installed, otherwise
#             `go run` of the pinned version (nothing is added to go.mod).
#   CACHE_DIR host directory that keeps the Go caches of container builds.

SHELL       := /bin/bash
.SHELLFLAGS := -o errexit -o pipefail -c
.DEFAULT_GOAL := build

PKG_NAME := modbus-tcp-simulator
GUI_BIN  := bin/modbus-tcp-simulator
CLI_BIN  := bin/modbus-tcp-mockserver
DIST_DIR := dist

GO     ?= go
DOCKER ?= docker

NFPM_VERSION := v2.49.0
NFPM ?= $(if $(shell command -v nfpm 2>/dev/null),nfpm,$(GO) run github.com/goreleaser/nfpm/v2/cmd/nfpm@$(NFPM_VERSION))

BUILDER_IMAGE ?= $(PKG_NAME)-builder:el9
CACHE_DIR     ?= $(or $(XDG_CACHE_HOME),$(HOME)/.cache)/$(PKG_NAME)-build

# --- version -----------------------------------------------------------------
# v1.2.3            -> 1.2.3
# v1.2.3-rc1        -> 1.2.3~rc1          (sorts before 1.2.3 in dpkg and rpm)
# v1.2.3-4-gabc1234 -> 1.2.3+4.gabc1234   (git describe: 4 commits after the tag)
VERSION ?= $(shell git describe --tags --match '[v0-9]*' 2>/dev/null || printf '0.0.0')
PKG_VERSION := $(shell printf '%s' '$(VERSION)' | sed -E -e 's/^v//' -e 's/-([0-9]+)-(g[0-9a-f]+)$$/+\1.\2/' -e 's/-/~/g')
ifeq ($(shell [[ '$(PKG_VERSION)' =~ ^[0-9][A-Za-z0-9.+~]*$$ ]] && printf ok),)
$(error VERSION '$(VERSION)' does not give a valid package version: it must start with a digit and contain only letters, digits and . + ~ -)
endif

# --- architecture ------------------------------------------------------------
PKG_ARCH := $(shell $(GO) env GOARCH 2>/dev/null)
ifeq ($(PKG_ARCH),)
PKG_ARCH := $(patsubst x86_64,amd64,$(patsubst aarch64,arm64,$(shell uname -m)))
endif
RPM_ARCH_amd64 := x86_64
RPM_ARCH_arm64 := aarch64
RPM_ARCH := $(or $(RPM_ARCH_$(PKG_ARCH)),$(PKG_ARCH))

DEB_FILE := $(DIST_DIR)/$(PKG_NAME)_$(PKG_VERSION)_$(PKG_ARCH).deb
RPM_FILE := $(DIST_DIR)/$(PKG_NAME)-$(PKG_VERSION)-1.$(RPM_ARCH).rpm

# --- build -------------------------------------------------------------------
# migrated_fynedo: FyneApp.toml sets [Migrations] fyneDo = true, the same tag
# build.ps1 passes for the GUI on Windows.
# PIE + full RELRO: the hardening distributions expect of packaged programs.
GO_BUILD := CGO_ENABLED=1 $(GO) build -trimpath -buildvcs=false -buildmode=pie \
	-ldflags "-s -w -linkmode=external -extldflags=-Wl,-z,relro,-z,now"
GUI_TAGS := migrated_fynedo

# Highest GLIBC_x.y symbol version the binaries reference; becomes the
# libc6/glibc dependency of the packages.
glibc_min = $(shell objdump -T $(GUI_BIN) $(CLI_BIN) 2>/dev/null | grep -o 'GLIBC_[0-9][0-9.]*' | sed 's/GLIBC_//' | sort -uV | tail -n 1)

.PHONY: build test deb rpm packages clean glibc-check deps-check icons builder-image help FORCE

build: $(GUI_BIN) $(CLI_BIN)

# Go decides what is up to date (its build cache makes a no-op build cheap).
$(GUI_BIN): FORCE
	$(GO_BUILD) -tags $(GUI_TAGS) -o $@ ./cmd/fynehmi

$(CLI_BIN): FORCE
	$(GO_BUILD) -o $@ ./cmd/mockserver

test:
	CGO_ENABLED=1 $(GO) test -buildvcs=false -tags $(GUI_TAGS) ./...

# Debian policy wants a changelog in every package; upstream keeps its release
# notes on GitHub, so this single entry points there.
build/changelog.gz: FORCE
	@mkdir -p build
	@printf '%s (%s) unstable; urgency=medium\n\n  * Release %s. Release notes:\n    https://github.com/rjboer/ModbusTCPSimulator/releases\n\n -- Roelof Jan Boer <r.j.boer2@gmail.com>  %s\n' \
		'$(PKG_NAME)' '$(PKG_VERSION)' '$(PKG_VERSION)' "$$(date -R -u)" \
		| gzip -9 -n > $@

deb: build build/changelog.gz
	@mkdir -p $(DIST_DIR)
	PKG_VERSION='$(PKG_VERSION)' PKG_ARCH='$(PKG_ARCH)' GLIBC_MIN='$(glibc_min)' \
		$(NFPM) package --config packaging/nfpm.yaml --packager deb --target $(DEB_FILE)

rpm: build
	@mkdir -p $(DIST_DIR)
	PKG_VERSION='$(PKG_VERSION)' PKG_ARCH='$(PKG_ARCH)' GLIBC_MIN='$(glibc_min)' \
		$(NFPM) package --config packaging/nfpm.yaml --packager rpm --target $(RPM_FILE)

packages: deb rpm

# Literal directory names on purpose: nothing a variable override can redirect.
clean:
	rm -rf ./bin ./build ./dist

# Print the glibc the built binaries need (2.34 when built with docker-build).
glibc-check: build
	@printf 'max GLIBC symbol version required: %s\n' '$(glibc_min)'

# Print the shared libraries the GUI links; compare with packaging/nfpm.yaml.
deps-check: build
	@objdump -p $(GUI_BIN) | awk '$$1 == "NEEDED" { print $$2 }'

# Maintainer target: re-render the PNG icons after editing the SVG
# (needs rsvg-convert from librsvg2-bin / librsvg2-tools).
icons:
	for size in 48 128 256; do \
		rsvg-convert -w $$size -h $$size packaging/icons/$(PKG_NAME).svg \
			-o packaging/icons/$(PKG_NAME)-$$size.png; \
	done

# --- container mode ----------------------------------------------------------
builder-image:
	$(DOCKER) build -t $(BUILDER_IMAGE) -f packaging/Dockerfile packaging

# `make docker-<target>` runs `make <target>` in the build image, as the
# invoking user so nothing root-owned lands in the tree. The version is
# resolved here because the image carries no git.
docker-%: builder-image
	@mkdir -p $(CACHE_DIR)/go-build $(CACHE_DIR)/go-mod
	$(DOCKER) run --rm \
		--user $(shell id -u):$(shell id -g) \
		--volume $(CURDIR):/src \
		--volume $(CACHE_DIR):/cache \
		--workdir /src \
		--env HOME=/cache \
		--env GOCACHE=/cache/go-build \
		--env GOMODCACHE=/cache/go-mod \
		$(BUILDER_IMAGE) \
		make $* VERSION='$(PKG_VERSION)'

help:
	@sed -n -e '/^#/!q' -e 's/^# \{0,1\}//p' $(firstword $(MAKEFILE_LIST))

FORCE:
