# 中兴 F50 安装与固件要求说明

中兴 F50（展锐 T760，ARM64 / `aarch64` 架构，支持 5G 与 TF 卡槽）出厂搭载的是**基于 Android 定制的官方固件**，而不是原生 OpenWrt。安装「哨影」网关服务前，需先确认你手上 F50 当前处于**官方原厂固件**还是**已刷 OpenWrt / Linux 固件**。

---

## 一、对固件的核心要求

无论哪种路线，F50 运行「哨影」需要满足以下 4 项条件：

| 能力项 | 用途 | 说明 |
|---|---|---|
| **ARM64 (`aarch64`) Linux 内核** | 运行 `sentry-gateway` | 本项目产物为 `CGO_ENABLED=0` **纯静态单二进制（约 4.1 MB）**，不依赖 glibc、SQLite 动态库或 Node.js，只要内核是 ARM64 Linux 即可直接运行 |
| **Root / Shell 权限** | 启动后台服务、挂载存储与运行 Tailscale | 官方出厂固件默认未开放，需要开启 ADB 或刷入已 Root / OpenWrt 固件 |
| **TUN 设备 (`/dev/net/tun`)** | 运行 Tailscale 组网 | 用于手机在 4G/5G 远程直连车内 F50 |
| **USB 存储能力（二选一）** | 读取 TeslaCam 视频 | **首选**：内核支持 `configfs / libcomposite` 或 `g_mass_storage`（用于模拟 Tesla U 盘）<br>**备用**：支持外接 USB Hub / OTG 读卡器只读挂载独立 U 盘/SSD |

---

## 二、如果是「官方原厂固件」应该怎么做？

官方出厂固件本质上是裁剪版 Android，**不能直接跑 OpenWrt 的 `procd` 或 `.ipk` 包**，但有两种可行路径：

### 路径 A：保留官方固件（免刷机，通过 ADB + 静态二进制运行）

适合不想承担刷砖风险、先验证整套链路的用户：

1. **开启 ADB 调试并确认权限**
   - 用数据线将 F50 连接电脑，通过中兴 F50 后台隐藏调试入口开启 ADB（不同官方固件版本入口与校验方式不同，请先确认你当前 F50 的精确固件版本号，避免盲目升级到封堵 ADB 的最新官方版）。
   - 电脑执行 `adb devices` 确认已识别，执行 `adb shell id` 确认是否具备 root（`uid=0`）或 shell 权限。

2. **检查内核是否支持模拟 U 盘（USB Gadget 闸门）**
   ```sh
   adb shell 'ls /sys/class/udc; ls /config/usb_gadget 2>/dev/null; getprop sys.usb.config'
   ```
   - 如果 `/config/usb_gadget` 存在且包含 `mass_storage` 功能，才具备“F50 直接模拟 Tesla U 盘”的基础条件；
   - 如果官方固件**未开启 `mass_storage`** 或只允许 RNDIS/ADB，切勿强行同时读写，直接走**备用方案**（或转路径 B 刷机）。

3. **推送并运行纯静态 `sentry-gateway`（无需编译环境）**
   先在 Mac 上交叉编译 ARM64 二进制：
   ```sh
   make build-openwrt
   tar -xzf dist/openwrt/tesla-sentry-0.1.0-linux-arm64.tar.gz -C /tmp/f50-pkg
   ```
   推送至 F50：
   ```sh
   adb push /tmp/f50-pkg/sentry-gateway /data/local/tmp/sentry-gateway
   adb push /tmp/f50-pkg/config.example.json /data/local/tmp/config.json
   adb shell chmod +x /data/local/tmp/sentry-gateway
   ```
   按你的实际存储路径修改 `/data/local/tmp/config.json` 中的 `storage_root` 和 `data_dir`（如 `/data/local/tmp/data`），然后后台启动：
   ```sh
   adb shell 'nohup /data/local/tmp/sentry-gateway -config /data/local/tmp/config.json >/data/local/tmp/sentry.log 2>&1 &'
   ```

4. **配置 Tailscale 与开机自启**
   - 在官方固件 Android 环境中安装 Tailscale（静态 Linux `tailscaled` + `tailscale` 或 Android APK，需开启 `/dev/net/tun`）；
   - 如具备 Root 权限，可通过启动脚本（如 `/data/adb/service.d/` 或厂商自启钩子）拉起 `sentry-gateway` 与 `tailscaled`。

> **官方固件局限提醒**：
> - 部分官方新版固件可能关闭 ADB、移除 `mass_storage` 或在重启后清理 `/data/local/tmp`；
> - 车机供电重启后，官方 Android 固件的 USB 枚举有时会被车机识别成网卡/MTP 而非纯 U 盘，稳定性弱于定制 Linux/OpenWrt。

---

### 路径 B：刷入 OpenWrt / Linux 固件（推荐长期稳定方案）

如果计划长期放在车里 7×24 稳定运行，并希望通过 USB Gadget 模拟 Tesla U 盘 + `procd` 守护自动拉起，建议刷入面向 F50 的社区 OpenWrt / Debian Linux 固件：

1. **刷机前必做准备**
   - 记录当前 F50 官方固件版本号；
   - 完整备份原厂分区（尤其是基带/NV/射频校准分区，避免丢 5G 信号和 IMEI）；
   - 选择明确标注支持 **ARM64 + `kmod-usb-gadget-mass-storage` + `kmod-fs-exfat` + `kmod-tun`** 的固件版本。

2. **第一步：跑 USB Gadget 硬件可行性闸门**
   ```sh
   scp deploy/openwrt/scripts/verify-usb-gadget.sh root@192.168.8.1:/tmp/
   ssh root@192.168.8.1 'sh /tmp/verify-usb-gadget.sh'
   ```
   - 全部 `[PASS]` → 启用 USB Gadget 模拟 U 盘，并配合 [usb-storage-sync.sh](../deploy/openwrt/scripts/usb-storage-sync.sh) 做安全只读切换扫描；
   - 出现 `[FAIL]` → 自动切备用路径：将 `/etc/tesla-sentry/config.json` 的 `storage_mode` 改为 `"external_usb"`，指向外置 U 盘/SSD 只读挂载点。

3. **第二步：一键安装「哨影」网关服务**
   ```sh
   make build-openwrt
   scp dist/openwrt/tesla-sentry-0.1.0-linux-arm64.tar.gz* root@192.168.8.1:/tmp/
   ssh root@192.168.8.1 '
     tar -xzf /tmp/tesla-sentry-0.1.0-linux-arm64.tar.gz -C /tmp &&
     sh /tmp/upgrade.sh /tmp/tesla-sentry-0.1.0-linux-arm64.tar.gz
   '
   ```
   脚本会自动校验 SHA-256、安装 `/usr/bin/sentry-gateway`、保留 `/etc/tesla-sentry/config.json`、注册 OpenWrt `procd` 自启服务并在健康检查失败时自动回滚。

4. **第三步：安装 Tailscale 并完成首次配网**
   ```sh
   opkg update && opkg install tailscale
   /etc/init.d/tailscale enable && /etc/init.d/tailscale start
   ```
   手机连上 F50 Wi-Fi，浏览器打开 `http://192.168.8.1:8080`：
   - 使用默认账号 `admin` / 默认密码 `tesla123` 登录并**按提示修改新密码**；
   - 在「网络与 Tailscale」页完成 Tailscale 登录；
   - 在「手机配对」页生成一次性配对码，点击 **「在“哨影” App 中直接配对」**（或扫码/从相册选图）即完成全部配置。

---

## 四、可选加速：安装 `ffmpeg` 开启 15fps 流畅省流

默认无 `ffmpeg` 时，省流模式使用零转码 2fps 关键帧流。由于 F50 搭载 8 核展锐 T760（含 4 颗 Cortex-A76 大核），只需在 F50 上安装 `ffmpeg`，网关会自动检测并开启 **480p @ 15fps H.264 低码率流畅省流**（单路仅约 **0.35 Mbps**，6 路合计约 **2.1 Mbps**），并自动后台预转码最新实时与哨兵片段、限制并发与线程防发热，同时使用 LRU 磁盘缓存（默认上限 300 MiB，可于 `config.json` 通过 `preview_fps` / `preview_cache_mb` / `ffmpeg_path` 调整）：

- **OpenWrt / Linux 固件**：
  ```sh
  opkg update && opkg install ffmpeg
  /etc/init.d/tesla-sentry restart
  ```
- **官方原厂固件（ADB 静态二进制）**：
  将 `linux-arm64` 静态编译的 `ffmpeg` 推送至 `/data/local/tmp/ffmpeg`（或 `/usr/bin/ffmpeg`）并 `chmod +x`，重启 `sentry-gateway` 即可自动识别生效。
