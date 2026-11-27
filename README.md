# 哨影（Tesla Sentry Gateway）

面向单车场景的 **轻量车载网关 + Tailscale + 原生 SwiftUI iOS App** 远程哨兵与行车记录查看系统。媒体数据全程走私网直连，不经云端中转；车辆状态从视频内嵌遥测（MP4 / SEI）按字段解析，有则以车载仪表与 HUD 呈现，无则自动隐藏。

---

## 一、支持哪些硬件设备？

`sentry-gateway` 采用 Go 静态编译（`CGO_ENABLED=0`，无 glibc / SQLite 动态库 / Node.js 依赖，单文件约 4~5 MB），**并不限于中兴 F50**，任何能运行 Linux（`arm64` / `arm` / `amd64`）的轻量设备均可部署：

| 设备类型 | 代表机型 | 推荐架构包 | 特点与适用场景 |
|---|---|---|---|
| **5G/4G 随身 Wi-Fi / 便携路由** | 中兴 F50（OpenWrt / Linux 或 ADB）、GL.iNet 便携路由、刷 Debian/OpenWrt 的随身 Wi-Fi | `linux-arm64` / `linux-arm` | 自带 SIM 卡槽与 Wi-Fi，离车也能通过 4G/5G + Tailscale 随时查看 |
| **树莓派 / ARM 开发板（SBC）** | Raspberry Pi Zero 2 W / Pi 4 / Pi 5、Orange Pi Zero 2W / 3、Radxa Zero、NanoPi | `linux-arm64` / `linux-arm` | 官方 Linux 原生支持 USB Gadget 模拟 U 盘（免折腾刷机），可配 4G 模块或连车库 Wi-Fi |
| **Linux / macOS 主机或 NAS** | x86_64 迷你主机、树莓派 NAS、macOS | `linux-amd64` / `darwin-arm64` | 适合车库同步、本地开发演示或外接读卡器查看 |

> **核心硬件要求（满足即可运行）**：
> 1. **系统架构**：Linux（`arm64` / `arm` / `amd64`）或 macOS（`arm64`）。
> 2. **存储接入（二选一）**：支持 Linux USB Gadget 模拟 U 盘（推荐，单线直插手套箱），或外接 U 盘 / TF 卡只读挂载。
> 3. **联网方式**：车载 4G/5G SIM 卡、车内热点或车库 Wi-Fi，配合 Tailscale 实现离车私网直连。

---

## 二、硬件怎么接？（以中兴 F50 为例，其他设备同理）

![车载网关接线与联网拓扑图](docs/f50-wiring.svg)

### 准备清单
- **网关设备**：如中兴 F50（刷入 OpenWrt / Linux 推荐；官方原厂固件见 [F50 安装与官方固件说明](docs/f50-installation.md)），或树莓派 Zero 2 W / Pi 4 等支持 USB Gadget 的开发板
- **高耐久 MicroSD（TF）卡**：建议 256GB / 512GB 监控级高耐久卡（如三星 PRO Endurance / 闪迪高耐久）
- **USB-A 转 Type-C 短款数据线**：15~30cm 弯头最佳，**必须支持数据传输**，不能用纯充电线（树莓派 Zero 2 W 则用 USB-A 转 Micro-USB 数据线接 DATA 口）
- **网络来源**：F50 / 4G 路由直接插 Nano-SIM 流量卡；无 SIM 卡槽的开发板可连车内/车库 Wi-Fi 或外接 4G 模块

### 接线方式（二选一）

| 方案 | 适用条件 | 具体接法 |
|---|---|---|
| **方案 A：单线直插手套箱（推荐）** | 固件/系统支持 USB Gadget 模拟 U 盘（执行 `verify-usb-gadget.sh` 全绿） | 1. 插好 TF 卡（及 SIM 卡）<br>2. 拔下特斯拉手套箱内的原厂 U 盘<br>3. 用 **支持数据传输的短线** 将网关直接插入手套箱 USB-A 口（车机同时供电并将其识别为行车记录仪 U 盘） |
| **方案 B：外置存储只读模式（备用）** | 官方固件或内核不支持 USB Gadget | 网关接中控/扶手箱 5V 供电，通过带供电 OTG Hub 以只读模式挂载独立 U 盘/SSD（⚠️ 切勿用物理分线器让车机和网关同时读写同一张 U 盘，以免损坏 exFAT 分区） |

> **装车避坑小贴士**：
> - 哨兵模式开启时，特斯拉手套箱 USB-A 口保持供电；若夏季手套箱高温或 5G 峰值功耗引起重启，建议在 F50 后台**锁定 4G 降功耗**并贴一块简易铝散热片。
> - 如果手套箱供电功率偏紧（如 Pi 4 或 5G 满载），可使用 5V 辅助供电线补电，确保电压稳定。

---

## 三、4 步完成部署与手机连接

### 第 1 步：检测硬件 USB Gadget 能力

SSH 登录网关设备（F50 / 树莓派 / OpenWrt 等），运行硬件可行性闸门脚本：

```sh
curl -fsSL https://raw.githubusercontent.com/lzytaro/tesla-sentry/main/deploy/openwrt/scripts/verify-usb-gadget.sh | sh
```

- 全部 `[PASS]` → 使用方案 A（默认 `usb_gadget` 模式）；
- 出现 `[FAIL]` → 使用方案 B（将 `/etc/tesla-sentry/config.json` 中 `storage_mode` 改为 `"external_usb"`）。
- 如使用 **中兴 F50 官方原厂固件（免刷机试跑）**，可通过 ADB 直接运行静态二进制，详见 [docs/f50-installation.md](docs/f50-installation.md)。

### 第 2 步：一键安装「哨影」网关

从 [GitHub Releases](https://github.com/lzytaro/tesla-sentry/releases/latest) 下载对应架构的压缩包（如 ARM64 设备选 `linux-arm64`，ARMv7 选 `linux-arm`，x86_64 选 `linux-amd64`）：

- **OpenWrt 设备（如 F50 / GL.iNet，自动注册 `procd` 自启与回滚）**：
  ```sh
  VER="0.1.1"
  ARCH="linux-arm64"
  BASE="https://github.com/lzytaro/tesla-sentry/releases/download/v${VER}"
  wget -O /tmp/tesla-sentry.tar.gz "${BASE}/tesla-sentry-${VER}-${ARCH}.tar.gz"
  wget -O /tmp/tesla-sentry.tar.gz.sha256 "${BASE}/tesla-sentry-${VER}-${ARCH}.tar.gz.sha256"
  tar -xzf /tmp/tesla-sentry.tar.gz -C /tmp upgrade.sh
  sh /tmp/upgrade.sh /tmp/tesla-sentry.tar.gz /tmp/tesla-sentry.tar.gz.sha256
  ```
- **通用 Linux / 树莓派（Debian / Raspberry Pi OS / Ubuntu 等）**：
  ```sh
  VER="0.1.1"
  ARCH="linux-arm64"
  BASE="https://github.com/lzytaro/tesla-sentry/releases/download/v${VER}"
  curl -fL -o /tmp/tesla-sentry.tar.gz "${BASE}/tesla-sentry-${VER}-${ARCH}.tar.gz"
  sudo mkdir -p /etc/tesla-sentry /var/lib/tesla-sentry
  tar -xzf /tmp/tesla-sentry.tar.gz -C /tmp
  sudo install -m 0755 /tmp/sentry-gateway /usr/local/bin/sentry-gateway
  sudo cp -n /tmp/config.example.json /etc/tesla-sentry/config.json
  # 试跑（正式使用建议配置 systemd 服务随系统自启）
  sudo /usr/local/bin/sentry-gateway -config /etc/tesla-sentry/config.json
  ```

> 服务默认监听 `0.0.0.0:8080`，配置文件位于 `/etc/tesla-sentry/config.json`（在线升级时自动保留）。

### 第 3 步：登录管理后台并配置 Tailscale

1. 手机连接网关所在局域网（如 F50 Wi-Fi 或车库路由器），浏览器访问：
   ```text
   http://<网关局域网IP>:8080
   ```
2. 使用默认管理员账号 **`admin`** / 默认密码 **`tesla123`** 登录，按提示**立即修改为 8 位以上新密码**（连续输错 5 次自动锁定 5 分钟）。
3. 如需离车远程查看，在网关上安装并启用 Tailscale：
   - OpenWrt：`opkg update && opkg install tailscale && /etc/init.d/tailscale enable && /etc/init.d/tailscale start`
   - Debian / 树莓派：`curl -fsSL https://tailscale.com/install.sh | sh`
   随后在管理后台「**网络与 Tailscale**」页完成认证，并在 iPhone 上登录同一 Tailscale 账号。

### 第 4 步：手机「哨影」App 配对连接

在管理后台「**手机配对**」页点击 **「生成配对码」**，任选一种方式绑定 iPhone：

1. **手机浏览器一键跳转（最省事）**：直接点击 **「在“哨影” App 中直接配对」**。
2. **扫码 / 相册识别**：打开「哨影」App →「设备」→「扫描后台二维码」（支持实时扫码或从相册选图）。
3. **局域网自动发现**：手机与网关在同一局域网时，在 App 配对页点 **「扫描局域网设备」** 自动填入地址，再复制粘贴一次性配对码即可。

### 后续在线升级（无需 SSH）

进入管理后台「**日志与系统 → 账号与系统**」，点击 **「从 GitHub 检查更新」**，发现新版本后点击 **「升级至 vX.Y.Z」** 即可自动从 GitHub Releases 下载、校验 SHA-256、备份旧版本并重启生效。

---

## 四、仓库结构与本地开发

- [gateway/](gateway/)：Go 网关服务（纯 Go SQLite 索引、只读 TeslaCam 扫描器、MP4/SEI 遥测解析、管理员鉴权与锁定、一次性配对与二维码、局域网 UDP 发现、HTTP Range 零转码流播、GitHub Release 在线检查与一键升级）
- [web/](web/)：网关本地管理后台（移动优先 Apple 风格，构建时通过 `go:embed` 内嵌进单二进制，无需 Node.js）
- [ios/](ios/)：SwiftUI 原生 iOS App「哨影」（XcodeGen 工程、4/6/N 路摄像头自适应、实时多路同看、局域网扫描发现、相机/相册扫码与 `shaoying://` 一键跳转配对、车载仪表与视频 HUD）
- [deploy/openwrt/](deploy/openwrt/)：OpenWrt `procd` 服务、USB Gadget 闸门检测脚本、安全只读同步脚本、交叉编译与带自动回滚的升级脚本
- [docs/](docs/)：[F50 安装与官方固件说明](docs/f50-installation.md) · [硬件验证手册](docs/hardware-verification.md) · [OpenWrt 部署指南](docs/deployment-openwrt.md) · [API 协议](docs/api-protocol.md) · [视频遥测规则](docs/video-telemetry.md)

```sh
# 1. 运行 Go 单元与集成测试
make test

# 2. 启动本地演示服务（自动生成 6 路 TeslaCam 样例与真实 SEI 遥测，后台 http://127.0.0.1:8080）
make run-demo

# 3. 交叉编译多平台网关升级包（linux/arm64 & linux/arm，含 SHA-256）
make build-openwrt

# 4. 生成并构建原生 SwiftUI iOS App（iOS Simulator）
make ios-build
```

---

## 五、免责与合规声明

- **独立开源项目**：本项目（「哨影 / Tesla Sentry Gateway」）为个人独立发起的非商业开源工具，**与 Tesla, Inc.、中兴通讯（ZTE）或任何硬件/车企均无官方关联、赞助或授权关系**；文中提及的 `Tesla`、`TeslaCam`、`中兴 F50` 等名称仅用于说明硬件与文件格式兼容性，其商标归各自权利人所有。
- **仅限个人自用与本地私网**：本工具仅读取车主自有外接存储介质中的标准行车记录/哨兵视频，不破解或介入车辆控制系统，不调用官方云端 API，不提供任何云端中转或代管服务。请勿将其用于商业多租户服务或违规网络代理。
- **隐私与法规遵守**：使用者应严格遵守所在地区的道路交通安全、数据安全及个人信息保护相关法律法规。如需在公开平台分享行车记录仪/哨兵视频，请务必对无关人员的面部、车牌及其他可识别隐私信息进行脱敏打码；驶入军事管理区、涉密单位等禁拍区域时应按规定关闭录制功能。
- **硬件安全与无担保声明**：刷写第三方固件、在高温密闭车内使用外接硬件均存在设备失保、过热或录像异常等风险，请选用合格线材与存储卡并定期检查车机录像状态。本项目基于 [MIT License](LICENSE) 按“现状（AS IS）”提供，作者不对任何数据丢失、硬件损坏或衍生损失承担责任。
