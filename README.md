# 哨影（Tesla Sentry Gateway）

面向单车场景的 **中兴 F50 车载网关 + Tailscale + 原生 SwiftUI iOS App** 远程哨兵与行车记录查看系统。媒体数据全程走私网直连，不经云端中转；车辆状态从视频内嵌遥测（MP4 / SEI）按字段解析，有则以特斯拉车机仪表与 HUD 呈现，无则自动隐藏。

---

## 一、中兴 F50 硬件怎么接？

![中兴 F50 车载接线与联网拓扑图](docs/f50-wiring.svg)

### 准备清单
- **中兴 F50**（已刷 OpenWrt / Linux 固件推荐；若仍为官方原厂固件见 [F50 安装与官方固件说明](docs/f50-installation.md)）
- **Nano-SIM 流量卡**（插进 F50 卡槽，提供车内 4G/5G 联网）
- **高耐久 MicroSD（TF）卡**（建议 256GB / 512GB，如三星 PRO Endurance / 闪迪高耐久，插进 F50 TF 卡槽）
- **USB-A 转 Type-C 短款数据线**（15~30cm 弯头最佳，**必须支持数据传输**，不能用纯充电线）

### 接线方式（二选一）

| 方案 | 适用条件 | 具体接法 |
|---|---|---|
| **方案 A：单线直插手套箱（推荐）** | 固件支持 USB Gadget 模拟 U 盘（执行 `verify-usb-gadget.sh` 全绿） | 1. 将 SIM 卡与 TF 卡插入 F50<br>2. 拔下特斯拉手套箱内的原厂 U 盘<br>3. 用 **USB-A → Type-C 数据线** 将 F50 直接插入手套箱 USB-A 口（车机同时供电并把 F50 识别为行车记录仪 U 盘） |
| **方案 B：外置存储只读模式（备用）** | 官方固件或内核不支持 USB Gadget | F50 接中控/扶手箱 5V 供电，通过带供电 OTG Hub 以只读模式挂载独立 U 盘/SSD（⚠️ 切勿用物理分线器让车机和 F50 同时读写同一张 U 盘，以免损坏 exFAT 分区） |

> **车内使用小贴士**：
> - 哨兵模式开启时，特斯拉手套箱 USB-A 口保持供电；若夏季车内高温或 5G 峰值功耗引起重启，建议在 F50 后台锁定 4G 并贴一块简易铝散热片。
> - 如果手套箱供电功率偏紧，可在车内改用带辅助供电的 USB-A 数据线或 5V Y 型线补电。

---

## 二、4 步完成部署与手机连接

### 第 1 步：确认 F50 固件与硬件能力

- **已刷 OpenWrt / Linux（推荐）**：SSH 登录 F50，运行硬件可行性闸门脚本：
  ```sh
  curl -fsSL https://raw.githubusercontent.com/lzytaro/tesla-sentry/main/deploy/openwrt/scripts/verify-usb-gadget.sh | sh
  ```
  全部 `[PASS]` 走方案 A（默认 `usb_gadget` 模式）；若有 `[FAIL]` 走方案 B（将 `/etc/tesla-sentry/config.json` 中 `storage_mode` 改为 `"external_usb"`）。
- **官方原厂固件（免刷机试跑）**：开启 ADB 后可直接推送 `linux-arm64` 纯静态二进制运行，详见 [docs/f50-installation.md](docs/f50-installation.md)。

### 第 2 步：在 F50 上一键安装「哨影」网关

直接从 [GitHub Releases](https://github.com/lzytaro/tesla-sentry/releases/latest) 下载 `linux-arm64` 升级包并执行安装（自动校验 SHA-256、注册 OpenWrt `procd` 开机自启、健康检查失败自动回滚）：

```sh
VER="0.1.1"
BASE="https://github.com/lzytaro/tesla-sentry/releases/download/v${VER}"
wget -O /tmp/tesla-sentry.tar.gz "${BASE}/tesla-sentry-${VER}-linux-arm64.tar.gz"
wget -O /tmp/tesla-sentry.tar.gz.sha256 "${BASE}/tesla-sentry-${VER}-linux-arm64.tar.gz.sha256"
tar -xzf /tmp/tesla-sentry.tar.gz -C /tmp upgrade.sh
sh /tmp/upgrade.sh /tmp/tesla-sentry.tar.gz /tmp/tesla-sentry.tar.gz.sha256
```

> 服务默认监听 `0.0.0.0:8080`，配置文件位于 `/etc/tesla-sentry/config.json`（升级时自动保留）。

### 第 3 步：登录管理后台并配置 Tailscale

1. 手机连接 F50 的 Wi-Fi（默认网段通常为 `192.168.8.1` 或 `192.168.0.1`），浏览器访问：
   ```text
   http://<F50局域网IP>:8080
   ```
2. 使用默认管理员账号 **`admin`** / 默认密码 **`tesla123`** 登录，按页面提示**立即修改为 8 位以上新密码**（连续输错 5 次会自动锁定 5 分钟）。
3. 如需离车远程查看，在 F50 上安装并启用 Tailscale：
   ```sh
   opkg update && opkg install tailscale
   /etc/init.d/tailscale enable && /etc/init.d/tailscale start
   ```
   随后在管理后台「**网络与 Tailscale**」页点击「启动 / 重新登录 Tailscale」完成认证，并在 iPhone 上安装登录同一账号的 Tailscale App。

### 第 4 步：手机「哨影」App 配对连接

在管理后台进入「**手机配对**」页，点击 **「生成配对码」**，任选以下一种方式绑定 iPhone：

1. **手机浏览器一键跳转（最省事）**：直接点页面上的 **「在“哨影” App 中直接配对」** 按钮。
2. **扫码 / 相册识别**：打开「哨影」App →「设备」→「扫描后台二维码」（支持实时扫码或从相册选择二维码截图）。
3. **局域网自动发现**：手机连着 F50 Wi-Fi 时，在 App 配对页点 **「扫描局域网设备」** 自动填入地址，再粘贴一次性配对码即可。

### 后续在线升级（无需 SSH）

进入管理后台「**日志与系统 → 账号与系统**」，点击 **「从 GitHub 检查更新」**，发现新版本后点击 **「升级至 vX.Y.Z」** 即可自动从 GitHub Releases 下载、校验 SHA-256、备份旧版本并重启生效。

---

## 三、仓库结构与本地开发

- [gateway/](gateway/)：Go 网关服务（纯 Go SQLite 索引、只读 TeslaCam 扫描器、MP4/SEI 遥测解析、管理员鉴权与锁定、一次性配对与二维码、局域网 UDP 发现、HTTP Range 零转码流播、GitHub Release 在线检查与一键升级）
- [web/](web/)：F50 本地管理后台（移动优先 Apple 风格，构建时通过 `go:embed` 内嵌进单二进制，无需 Node.js）
- [ios/](ios/)：SwiftUI 原生 iOS App「哨影」（XcodeGen 工程、4/6/N 路摄像头自适应、实时多路同看、局域网扫描发现、相机/相册扫码与 `shaoying://` 一键跳转配对、特斯拉仪表盘与视频 HUD）
- [deploy/openwrt/](deploy/openwrt/)：OpenWrt `procd` 服务、USB Gadget 闸门检测脚本、安全只读同步脚本、交叉编译与带自动回滚的升级脚本
- [docs/](docs/)：[F50 安装与官方固件说明](docs/f50-installation.md) · [硬件验证手册](docs/hardware-verification.md) · [OpenWrt 部署指南](docs/deployment-openwrt.md) · [API 协议](docs/api-protocol.md) · [视频遥测规则](docs/video-telemetry.md)

```sh
# 1. 运行 Go 单元与集成测试
make test

# 2. 启动本地演示服务（自动生成 6 路 TeslaCam 样例与真实 SEI 遥测，后台 http://127.0.0.1:8080）
make run-demo

# 3. 交叉编译 OpenWrt F50 升级包（linux/arm64 & linux/arm，含 SHA-256）
make build-openwrt

# 4. 生成并构建原生 SwiftUI iOS App（iOS Simulator）
make ios-build
```
