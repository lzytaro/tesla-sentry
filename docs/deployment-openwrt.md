# OpenWrt F50 部署、升级与故障排查指南

## 1. 交叉编译打包

在开发机执行（无需 C 交叉编译器，SQLite 为纯 Go 实现，管理后台已通过 `go:embed` 内嵌）：

```sh
make build-openwrt
```

产物位于 `dist/openwrt/`：
- `tesla-sentry-0.1.0-linux-arm64.tar.gz` 及 `.sha256`
- `tesla-sentry-0.1.0-linux-arm.tar.gz` 及 `.sha256`

## 2. 首次部署到 F50

```sh
scp dist/openwrt/tesla-sentry-0.1.0-linux-arm64.tar.gz* root@192.168.8.1:/tmp/
ssh root@192.168.8.1 '
  tar -xzf /tmp/tesla-sentry-0.1.0-linux-arm64.tar.gz -C /tmp &&
  sh /tmp/upgrade.sh /tmp/tesla-sentry-0.1.0-linux-arm64.tar.gz
'
```

配置文件持久保存在 `/etc/tesla-sentry/config.json`，升级时不会被覆盖。

## 3. 首次配网与绑定 iPhone

1. 手机连接 F50 本地 Wi-Fi，打开 `http://192.168.8.1:8080`。
2. 在「Tailscale」页面点击登录认证，在官方 Tailscale iOS App 中登录同一 tailnet。
3. 在「手机配对」页面点击「生成新配对码」。
4. 打开原生 SwiftUI App 输入网关地址与 8 位一次性配对码（或粘贴二维码内容）完成绑定。

## 4. 升级与自动回滚

使用 `upgrade.sh` 执行升级时，脚本会：
1. 校验 `.sha256`；
2. 保留 `/etc/tesla-sentry/config.json`；
3. 备份旧二进制至 `/usr/bin/sentry-gateway.prev`；
4. 重启 `procd` 服务并探测 `/api/v1/health`，若健康检查失败自动回滚到旧版本。

## 5. 常见故障排查

- **USB 未识别**：先执行 `verify-usb-gadget.sh`，若 UDC 不可用请将 `storage_mode` 切换为 `external_usb`。
- **Tailscale 断线**：连接 F50 本地 Wi-Fi 访问后台「Tailscale」页面重新认证；断线恢复后服务会自动刷新状态。
- **SQLite 索引异常**：服务启动时自动执行 `PRAGMA quick_check`，如检测到损坏会自动备份坏库、重建表结构并从 TeslaCam 目录全量重建索引，绝不触碰原始 MP4 文件。
