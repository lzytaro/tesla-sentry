# 哨影（Tesla Sentry Gateway）

面向单车场景的 **F50 网关 + Tailscale + 原生 SwiftUI iOS App** 远程哨兵与行车记录查看系统。媒体数据全程走私网直连，不经云端中转；车辆状态仅从视频文件内嵌遥测（MP4 / SEI）中按字段解析，有则以特斯拉车机仪表与 HUD 呈现，无则自动隐藏。

## 仓库结构

- [gateway/](gateway/)：Go 网关服务（纯 Go SQLite 索引、只读 TeslaCam 扫描器、MP4/SEI 遥测解析、管理员鉴权与 5 次锁定、一次性配对与二维码、局域网 UDP 发现、HTTP Range 零转码流播、GitHub Release 在线检查与一键升级）
- [web/](web/)：F50 本地管理后台（移动优先 Apple 风格，构建时通过 `go:embed` 内嵌进单二进制，无需 Node.js）
- [ios/](ios/)：SwiftUI 原生 iOS App「哨影」（XcodeGen 工程、4/6/N 路摄像头自适应、实时多路同看、局域网扫描发现、相机/相册扫码与 `shaoying://` 一键跳转配对、特斯拉仪表盘与视频 HUD）
- [deploy/openwrt/](deploy/openwrt/)：OpenWrt `procd` 服务、第一阶段 USB Gadget 可行性闸门检测脚本、安全只读同步脚本、交叉编译与带自动回滚的升级脚本
- [docs/](docs/)：[F50 安装与官方固件说明](docs/f50-installation.md)、[硬件验证手册](docs/hardware-verification.md)、[API 协议](docs/api-protocol.md)、[OpenWrt 部署指南](docs/deployment-openwrt.md)、[视频遥测规则](docs/video-telemetry.md)、[品牌 Logo](docs/brand-logo.jpg)、[高保真 UI 概念图](docs/ui-concept.jpg)
- [ui-prototype.html](ui-prototype.html)：单文件高保真可交互 UI 原型（浏览器直接打开即可预览）

## 快速体验与构建

```sh
# 1. 运行 Go 单元与集成测试（含 6 路扫描、SEI 解析、Range 播放、配对安全、SQLite 损坏重建）
make test

# 2. 启动本地演示服务（自动生成 6 路 TeslaCam 样例与真实 SEI 遥测并开启本地管理后台 http://127.0.0.1:8080）
make run-demo

# 3. 交叉编译 OpenWrt F50 升级包（linux/arm64 & linux/arm，含 SHA-256）
make build-openwrt

# 4. 生成并构建原生 SwiftUI iOS App（iOS Simulator）
make ios-build
```
