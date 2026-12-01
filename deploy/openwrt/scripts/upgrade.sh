#!/bin/sh
# Safe F50 OpenWrt upgrade script with SHA-256 verification, config preservation, and automatic rollback.
set -eu

TARBALL="${1:-}"
CHECKSUM_FILE="${2:-${TARBALL}.sha256}"
BIN_PATH="/usr/bin/sentry-gateway"
BACKUP_PATH="/usr/bin/sentry-gateway.prev"
HEALTH_URL="http://127.0.0.1:8080/api/v1/health"

if [ -z "$TARBALL" ] || [ ! -f "$TARBALL" ]; then
  echo "Usage: $0 <tesla-sentry-x.y.z-linux-arch.tar.gz> [checksum.sha256]" >&2
  exit 1
fi

if [ -f "$CHECKSUM_FILE" ]; then
  echo "Verifying SHA-256 checksum..."
  EXPECTED="$(awk '{print $1}' "$CHECKSUM_FILE")"
  ACTUAL="$(sha256sum "$TARBALL" | awk '{print $1}')"
  if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "Checksum mismatch! Aborting upgrade." >&2
    exit 2
  fi
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
tar -xzf "$TARBALL" -C "$WORK_DIR"

if [ ! -f "$WORK_DIR/sentry-gateway" ]; then
  echo "Invalid package: missing sentry-gateway binary" >&2
  exit 3
fi

# Preserve /etc/tesla-sentry/config.json if already configured
mkdir -p /etc/tesla-sentry /etc/tesla-sentry/data /mnt/teslacam-ro
if [ ! -f /etc/tesla-sentry/config.json ] && [ -f "$WORK_DIR/config.example.json" ]; then
  cp "$WORK_DIR/config.example.json" /etc/tesla-sentry/config.json
fi
# Migrate volatile /var/lib/tesla-sentry (tmpfs on OpenWrt) to persistent /etc/tesla-sentry/data
if [ -f /etc/tesla-sentry/config.json ] && grep -q '"/var/lib/tesla-sentry"' /etc/tesla-sentry/config.json; then
  if [ -f /var/lib/tesla-sentry/sentry-index.db ] && [ ! -f /etc/tesla-sentry/data/sentry-index.db ]; then
    cp /var/lib/tesla-sentry/sentry-index.db* /etc/tesla-sentry/data/ 2>/dev/null || true
  fi
  sed -i 's|"/var/lib/tesla-sentry"|"/etc/tesla-sentry/data"|g' /etc/tesla-sentry/config.json
fi

# Disable legacy external tesla-usb-gadget helper if present (now built directly into sentry-gateway)
if [ -x /etc/init.d/tesla-usb-gadget ]; then
  /etc/init.d/tesla-usb-gadget stop 2>/dev/null || true
  /etc/init.d/tesla-usb-gadget disable 2>/dev/null || true
  rm -f /etc/init.d/tesla-usb-gadget /usr/bin/tesla-cam-sync.sh
fi

/etc/init.d/tesla-sentry stop 2>/dev/null || true
if [ -f "$BIN_PATH" ]; then
  cp "$BIN_PATH" "$BACKUP_PATH"
fi

cp "$WORK_DIR/sentry-gateway" "$BIN_PATH"
chmod +x "$BIN_PATH"

if [ -f "$WORK_DIR/tesla-sentry.init" ]; then
  cp "$WORK_DIR/tesla-sentry.init" /etc/init.d/tesla-sentry
  chmod +x /etc/init.d/tesla-sentry
  /etc/init.d/tesla-sentry enable 2>/dev/null || true
fi

/etc/init.d/tesla-sentry start
if command -v curl >/dev/null 2>&1; then
  for i in 1 2 3 4 5 6 7 8 9 10; do
    sleep 1
    if curl -sf "$HEALTH_URL" >/dev/null; then
      echo "Upgrade succeeded and healthcheck passed."
      exit 0
    fi
  done
else
  sleep 2
  exit 0
fi

echo "Healthcheck failed! Rolling back to previous binary..." >&2
/etc/init.d/tesla-sentry stop 2>/dev/null || true
if [ -f "$BACKUP_PATH" ]; then
  mv "$BACKUP_PATH" "$BIN_PATH"
  /etc/init.d/tesla-sentry start || true
fi
exit 4
