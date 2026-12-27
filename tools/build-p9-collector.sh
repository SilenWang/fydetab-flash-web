#!/bin/bash
# P9: cross-build the on-device log collector for the debug image.
#
#   pixi run p9-collector                 -> dist/p9/thoriumos-lbdump (linux/arm64)
#   pixi run p9-collector -- /path/out    -> custom output path
#
# The binary is pure Go (no cgo), so it runs on the board's aarch64 ChrootOS
# rootfs as-is. It is installed by the thoriumos-lbdump ebuild, and only into
# debug images (USE=thoriumos_lbdump).
set -euo pipefail

OUT="${1:-dist/p9/thoriumos-lbdump}"
mkdir -p "$(dirname "$OUT")"

export CGO_ENABLED=0
export GOOS=linux
export GOARCH=arm64
# -trimpath keeps the build reproducible, -s -w keeps the image small.
go build -trimpath -ldflags='-s -w' -o "$OUT" ./cmd/lbdumpd

echo "P9_COLLECTOR_OK path=$OUT bytes=$(stat -c %s "$OUT" 2>/dev/null || stat -f %z "$OUT") sha256=$(sha256sum "$OUT" 2>/dev/null | awk '{print $1}' || shasum -a 256 "$OUT" | awk '{print $1}')"
