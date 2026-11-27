# HTTP API 协议说明（v1）

媒体数据全程直连，不经过云端中转；所有历史 MP4 通过 `http.ServeContent` 原样流式传输，支持 HTTP `Range`（`206 Partial Content`）与断点续播，避免 F50 重新编码。

## 认证边界

- **本地管理面（F50 Wi-Fi）**：提供嵌入式网页后台、Tailscale 认证引导、一次性配对码生成与撤销、本地诊断。
- **远程访问面（Tailscale）**：除 `/api/v1/health` 与 `/api/v1/pair/claim` 外，全部接口需要携带配对后签发的 `Authorization: Bearer <token>`（视频播放 URL 亦支持 `?token=<token>` 以兼容 `AVPlayer`）。

## 接口列表

| 方法与路径 | 作用域 | 说明 |
|---|---|---|
| `GET /api/v1/health` | 公开 | 服务健康检查与版本 |
| `GET /api/v1/device` | 需认证 | 网关身份、车辆名、Tailscale 地址与在线状态 |
| `GET /api/v1/storage` | 需认证 | USB 存储连接状态、容量、已识别摄像头（4/6/N 路） |
| `POST /api/v1/storage/scan` | 本地管理 | 触发增量扫描（加 `?rebuild=1` 执行全量重建） |
| `GET /api/v1/tailscale/status` | 本地管理 | 查询 Tailscale 登录状态与节点 IP |
| `POST /api/v1/tailscale/auth/start` | 本地管理 | 启动 Tailscale 登录流程并返回认证链接 |
| `POST /api/v1/pair/start` | 本地管理 | 生成一次性 8 位配对码与二维码负载（仅存哈希，10 分钟过期） |
| `POST /api/v1/pair/claim` | 公开 | 消费一次性配对码并签发 iOS Bearer Token（重复使用返回 409，过期返回 410） |
| `GET /api/v1/pair/devices` | 本地管理 | 列出已绑定 iPhone |
| `POST /api/v1/pair/revoke` | 本地管理 | 立即撤销指定 iPhone 访问凭据 |
| `GET /api/v1/events` | 需认证 | 多路分组事件列表（支持 `event_type` / `camera` / `date` 筛选） |
| `GET /api/v1/events/{id}` | 需认证 | 单个事件详情（含所有摄像头片段、触发镜头及可选 SEI 遥测） |
| `GET /api/v1/clips` | 需认证 | 单片段列表 |
| `GET /api/v1/clips/{id}` | 需认证 | 单片段详情 |
| `GET /api/v1/clips/{id}/stream` | 需认证 | 支持 HTTP Range 的原始 MP4 流播放 |
| `GET /api/v1/clips/{id}/download` | 需认证 | 带 `Content-Disposition: attachment` 的原片下载 |
| `GET /api/v1/clips/{id}/telemetry` | 需认证 | 片段内嵌 SEI 遥测（缺失时返回 `has_telemetry: false`） |
| `GET /api/v1/live/capabilities` | 需认证 | 探测实时能力（`webrtc` → `rolling_clip` → `unsupported`）与动态摄像头列表 |
| `POST /api/v1/live/session` | 需认证 | 创建多路实时/近实时会话 |
| `GET /api/v1/live/rolling/{camera}` | 需认证 | 近实时滚动回放（最新已完成 MP4，支持 Range） |
| `GET /api/v1/diagnostics` | 本地管理 | 人类可读诊断日志 |
| `GET /api/v1/system/version` | 本地管理 | 软件版本、运行架构与 procd 状态 |
