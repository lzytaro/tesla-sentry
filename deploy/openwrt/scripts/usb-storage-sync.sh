#!/bin/sh
# Safe USB Gadget <-> Read-Only Snapshot Sync Helper for OpenWrt F50
# Prevents concurrent read/write corruption between Tesla car and Linux host.
set -eu

BACKING_IMG="${BACKING_IMG:-/mnt/data/teslacam.img}"
MOUNT_DIR="${MOUNT_DIR:-/mnt/teslacam-ro}"
GADGET_LUN="${GADGET_LUN:-/sys/kernel/config/usb_gadget/teslacam/functions/mass_storage.0/lun.0/file}"

if [ ! -f "$BACKING_IMG" ]; then
  echo "backing image not found: $BACKING_IMG" >&2
  exit 1
fi

mkdir -p "$MOUNT_DIR"

# 1. Detach LUN cleanly from car only during brief quiesce window if gadget is active
if [ -w "$GADGET_LUN" ]; then
  echo "" > "$GADGET_LUN"
  sync
fi

# 2. Mount read-only on Linux so original TeslaCam files are never mutated
umount "$MOUNT_DIR" 2>/dev/null || true
mount -o loop,ro,noload "$BACKING_IMG" "$MOUNT_DIR" 2>/dev/null || mount -o loop,ro "$BACKING_IMG" "$MOUNT_DIR"

# 3. Trigger incremental scan via local admin API
if command -v curl >/dev/null 2>&1; then
  curl -sf -X POST "http://127.0.0.1:8080/api/v1/storage/scan" >/dev/null || true
fi

# 4. Unmount read-only view and re-expose backing image to Tesla car
umount "$MOUNT_DIR" 2>/dev/null || true
if [ -w "$GADGET_LUN" ]; then
  echo "$BACKING_IMG" > "$GADGET_LUN"
fi
