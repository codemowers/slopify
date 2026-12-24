#!/bin/sh
# Build OpenWrt speaker images: compile the static player here, then add it to
# the official Image Builder's output with official packages only.
# Usage: build.sh [profile...] (default: rpi-3 rpi-4 rpi-5)
# Optional environment: SLOPIFY_SERVER, SSH_AUTHORIZED_KEYS (key text),
# EXTRA_PACKAGES, PLAYER_BUILD_TAGS (for example no_alac), OUT (default dist/openwrt).
set -eu
umask 022
repo="$(cd "$(dirname "$0")/.." && pwd)"
out="${OUT:-$repo/dist/openwrt}"
build_time=$(date -u +%Y-%m-%dT%H:%M:%SZ)
build_version=$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)
[ $# -gt 0 ] || set -- rpi-3 rpi-4 rpi-5
for profile in "$@"; do
	SLOPIFY_OPENWRT="$repo/appliance"
	SLOPIFY_EXTRA_TOOLS=
	SLOPIFY_EXTRA_FILES=
	# Profiles are selected at runtime from the appliance/profiles directory.
	# shellcheck disable=SC1090
	. "$SLOPIFY_OPENWRT/profiles/$profile.sh"
	bin="$out/.player-$profile"
	mkdir -p "$out/$profile" "$bin"
	(cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH="$SLOPIFY_GOARCH" GOARM="${SLOPIFY_GOARM:-}" GOMIPS="${SLOPIFY_GOMIPS:-softfloat}" \
		go build -tags "${PLAYER_BUILD_TAGS:-}" -trimpath -ldflags="-s -w -X main.buildTime=$build_time -X main.buildVersion=$build_version" -o "$bin/slopify-player" ./player
	CGO_ENABLED=0 GOOS=linux GOARCH="$SLOPIFY_GOARCH" GOARM="${SLOPIFY_GOARM:-}" GOMIPS="${SLOPIFY_GOMIPS:-softfloat}" go build -trimpath -ldflags='-s -w' -o "$bin/slopify-ir" ./player/tools/ir
	for tool in $SLOPIFY_EXTRA_TOOLS; do
		CGO_ENABLED=0 GOOS=linux GOARCH="$SLOPIFY_GOARCH" GOARM="${SLOPIFY_GOARM:-}" GOMIPS="${SLOPIFY_GOMIPS:-softfloat}" go build -trimpath -ldflags='-s -w' -o "$bin/${tool##*/}" "./$tool"
	done)
	for file in $SLOPIFY_EXTRA_FILES; do
		cp "$repo/$file" "$bin/"
	done
	# The container runs as its own unprivileged user.
	chmod a+rwx "$out/$profile"
	docker run --rm -v "$repo/appliance:/slopify:ro" -v "$bin:/player:ro" -v "$out/$profile:/out" \
		-e PROFILE_NAME="$profile" -e SLOPIFY_SERVER="${SLOPIFY_SERVER:-}" \
		-e SSH_AUTHORIZED_KEYS="${SSH_AUTHORIZED_KEYS:-}" -e EXTRA_PACKAGES="${EXTRA_PACKAGES:-}" \
		"openwrt/imagebuilder:$SLOPIFY_IMAGEBUILDER" sh /slopify/image-build.sh
	rm -rf "$bin"
done
