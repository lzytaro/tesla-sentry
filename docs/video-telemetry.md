# 视频遥测解析

## 规则

Tesla Sentry Gateway 采用纯视频数据模式：不调用 Tesla Fleet API，不读取车辆实时接口。

F50 扫描 TeslaCam MP4 文件时，解析器尝试读取视频流中的可选遥测信息。解析结果与视频片段绑定，不能代表当前车辆状态。

## 可选字段

首版按字段独立处理，检测到什么显示什么：

- `timestamp`
- `speed`
- `gear`
- `steering_angle`
- `autopilot_state`
- `gps`
- `lights`

字段不存在、解析失败或版本不兼容时，返回 `null`，客户端隐藏对应 HUD，不使用其他字段推断。

## UI 约束

- 播放器中的速度、挡位、车灯等信息必须标注为“视频遥测”。
- 网关在线状态只表示 F50/Tailscale 在线。
- 不显示“车辆当前在线”“当前车速”等需要 Fleet API 的文案。
- 对单个片段显示“未检测到遥测”即可，不阻塞视频播放。
