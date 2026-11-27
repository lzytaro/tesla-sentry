# F50 硬件与 USB Gadget 可行性验证手册

USB Gadget 模拟 Tesla U 盘是本项目的第一阶段硬性闸门。不同批次 F50 的主控、USB 控制器和 OpenWrt 固件存在差异，不能凭型号直接假定可行。

## 1. 第一阶段验证步骤

将 [verify-usb-gadget.sh](../deploy/openwrt/scripts/verify-usb-gadget.sh) 上传至 F50 并执行：

```sh
sh verify-usb-gadget.sh
```

脚本会依次检查：

1. `/sys/class/udc` 是否存在可用的 USB Device Controller（支持 device / dual-role 模式）。
2. 内核是否具备 `libcomposite` 或 `g_mass_storage` 模块。
3. 文件系统工具（`mkfs.vfat` / `mkfs.exfat` / `fsck.fat` / `losetup`）是否齐全。

## 2. 实车验收清单

- [ ] 车机识别 F50 暴露的 FAT32/exFAT 存储设备。
- [ ] 车机能正常格式化或创建 `TeslaCam` 目录及 `RecentClips` / `SavedClips` / `SentryClips`。
- [ ] 使用 [usb-storage-sync.sh](../deploy/openwrt/scripts/usb-storage-sync.sh) 做安全状态切换只读扫描，避免车机与 Linux 同时读写同一文件系统导致损坏。
- [ ] 使用 `fsck.fat -n` 确认无文件系统错误。
- [ ] 拔插、电源重启、车机休眠唤醒后服务能自动恢复。
- [ ] 连续写入 24 小时无挂载丢失或崩溃。

## 3. 强制备用路径（外置 U 盘 / SSD 适配器）

如果任意一项闸门验证不通过：

1. 将 `/etc/tesla-sentry/config.json` 中 `storage_mode` 改为 `"external_usb"`。
2. 将 `storage_root` 指向外置 U 盘 / SSD 只读挂载点（例如 `/mnt/usb-teslacam`）。
3. 网关其余索引、SEI 遥测解析、Tailscale 连通和 iOS App 均无需修改。
