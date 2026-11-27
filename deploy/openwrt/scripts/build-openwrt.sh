#!/bin/sh
# Cross-compile Tesla Sentry Gateway for OpenWrt F50 targets with embedded web console
# and generate versioned upgrade tarballs with SHA-256 checksums.
set -eu

ROOT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)"
VERSION="${VERSION:-0.1.0}"
OUT_DIR="${OUT_DIR:-$ROOT_DIR/dist/openwrt}"
TARGETS="${TARGETS:-linux/arm64 linux/arm}"

mkdir -p "$OUT_DIR" "$ROOT_DIR/gateway/internal/webassets/dist"
cp "$ROOT_DIR/web/index.html" "$ROOT_DIR/web/logo.svg" "$ROOT_DIR/gateway/internal/webassets/dist/"

for target in $TARGETS; do
  GOOS="${target%/*}"
  GOARCH="${target#*/}"
  STAGE="$OUT_DIR/pkg-${GOOS}-${GOARCH}"
  rm -rf "$STAGE"
  mkdir -p "$STAGE"

  echo "Building sentry-gateway v${VERSION} for ${GOOS}/${GOARCH}..."
  (
    cd "$ROOT_DIR/gateway"
    CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
      go build -trimpath -ldflags="-s -w -X github.com/lzytaro/tesla-sentry/gateway/internal/api.AppVersion=${VERSION}" \
      -o "$STAGE/sentry-gateway" ./cmd/sentry-gateway
  )

  cp "$ROOT_DIR/deploy/openwrt/files/tesla-sentry.init" "$STAGE/tesla-sentry.init"
  cp "$ROOT_DIR/deploy/openwrt/files/config.example.json" "$STAGE/config.example.json"
  cp "$ROOT_DIR/deploy/openwrt/scripts/verify-usb-gadget.sh" "$STAGE/verify-usb-gadget.sh"
  cp "$ROOT_DIR/deploy/openwrt/scripts/usb-storage-sync.sh" "$STAGE/usb-storage-sync.sh"
  cp "$ROOT_DIR/deploy/openwrt/scripts/upgrade.sh" "$STAGE/upgrade.sh"
  printf '{"version":"%s","os":"%s","arch":"%s"}\n' "$VERSION" "$GOOS" "$GOARCH" > "$STAGE/manifest.json"

  TARBALL="$OUT_DIR/tesla-sentry-${VERSION}-${GOOS}-${GOARCH}.tar.gz"
  tar -czf "$TARBALL" -C "$STAGE" .
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$TARBALL" > "${TARBALL}.sha256"
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$TARBALL" > "${TARBALL}.sha256"
  fi
  rm -rf "$STAGE"
  echo "Created: $TARBALL"
done
