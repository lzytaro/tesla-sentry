#!/bin/sh
# Phase-1 Hardware Feasibility Gate: F50 OpenWrt USB Gadget Verification Script
# Verifies whether this F50 unit can safely emulate a TeslaCam USB storage device.
set -eu

echo "=== Tesla Sentry Gateway · F50 USB Gadget 可行性闸门检测 ==="
echo "内核版本: $(uname -a)"
echo "CPU 架构: $(uname -m)"

UDC_LIST=""
if [ -d /sys/class/udc ]; then
  UDC_LIST="$(ls /sys/class/udc 2>/dev/null || true)"
fi

if [ -n "$UDC_LIST" ]; then
  echo "[PASS] 检测到 USB Device Controller (UDC): $UDC_LIST"
else
  echo "[FAIL] 未在 /sys/class/udc 检测到 UDC 设备。"
  echo "       当前固件/硬件不支持 USB Gadget 模拟 U 盘，请切换至备用路径：外置 U 盘/SSD 只读适配器 (storage_mode=external_usb)。"
  exit 2
fi

if [ -d /sys/kernel/config/usb_gadget ] || modprobe -n libcomposite 2>/dev/null; then
  echo "[PASS] 内核支持 configfs / libcomposite"
elif modprobe -n g_mass_storage 2>/dev/null; then
  echo "[PASS] 内核支持 g_mass_storage 模块"
else
  echo "[FAIL] 未找到 libcomposite 或 g_mass_storage 内核模块。"
  echo "       请安装 kmod-usb-gadget / kmod-usb-gadget-mass-storage，或改用外置 U 盘/SSD 模式。"
  exit 3
fi

for tool in mkfs.vfat mkfs.exfat fsck.fat losetup mount; do
  if command -v "$tool" >/dev/null 2>&1; then
    echo "[OK] 工具可用: $tool"
  else
    echo "[WARN] 缺少工具: $tool"
  fi
done

echo ""
echo "=== 下一步实车验证清单 ==="
echo "1. 创建 FAT32/exFAT 镜像并挂载为 mass_storage gadget（注意不要让车机和 Linux 同时读写同一文件系统）。"
echo "2. 插入 Tesla 车载 USB 口，确认车机识别并可创建 TeslaCam 目录。"
echo "3. 运行 usb-storage-sync.sh 执行安全只读切换扫描，并用 fsck.fat -n 检查零损坏。"
echo "4. 验证拔插、车机休眠唤醒、F50 断电重启及 24 小时连续写入稳定性。"
