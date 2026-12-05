import Foundation

enum EventType: String, Codable, CaseIterable, Identifiable {
    case sentry
    case recent
    case saved

    var id: String { rawValue }

    var displayTitle: String {
        switch self {
        case .sentry: return "哨兵事件"
        case .recent: return "行车记录"
        case .saved: return "已保存"
        }
    }
}

struct CameraInfo: Codable, Identifiable, Hashable {
    let id: String
    let label: String
    let order: Int

    static func sorted(_ cameras: [CameraInfo]) -> [CameraInfo] {
        cameras.sorted { $0.order < $1.order }
    }

    static let defaultFour: [CameraInfo] = [
        CameraInfo(id: "front", label: "前视", order: 10),
        CameraInfo(id: "back", label: "后视", order: 20),
        CameraInfo(id: "left", label: "左侧", order: 50),
        CameraInfo(id: "right", label: "右侧", order: 60),
    ]
}

struct VideoTelemetry: Codable, Equatable {
    let timestamp: Date?
    let speedKmh: Double?
    let gear: String?
    let steeringAngle: Double?
    let turnSignal: String?
    let brakeActive: Bool?
    let autopilotOn: Bool?
    let autopilotMode: String?
    let latitude: Double?
    let longitude: Double?
    let lights: String?

    enum CodingKeys: String, CodingKey {
        case timestamp
        case speedKmh = "speed_kmh"
        case gear
        case steeringAngle = "steering_angle"
        case turnSignal = "turn_signal"
        case brakeActive = "brake_active"
        case autopilotOn = "autopilot_on"
        case autopilotMode = "autopilot_mode"
        case latitude
        case longitude
        case lights
    }

    var hasData: Bool {
        speedKmh != nil || gear != nil || steeringAngle != nil || turnSignal != nil || brakeActive != nil || autopilotOn != nil || (latitude != nil && longitude != nil)
    }

    var formattedGPS: String? {
        guard let lat = latitude, let lon = longitude else { return nil }
        let ns = lat >= 0 ? "N" : "S"
        let ew = lon >= 0 ? "E" : "W"
        return String(format: "%.2f°%@, %.2f°%@", abs(lat), ns, abs(lon), ew)
    }

    var formattedSteeringAngle: String? {
        guard let deg = steeringAngle else { return nil }
        if abs(deg) < 0.05 { return "0.0°" }
        return String(format: "%+.1f°", deg)
    }

    var isAutopilotEngaged: Bool {
        if autopilotOn == true { return true }
        switch autopilotMode?.lowercased() {
        case "fsd", "autosteer", "tacc":
            return true
        default:
            return false
        }
    }

    /// Short Tesla-style badge for HUD / compact strip ("FSD" / "AP" / "TACC") when engaged.
    var autopilotShortBadge: String? {
        switch autopilotMode?.lowercased() {
        case "fsd":
            return "FSD"
        case "autosteer":
            return "AP"
        case "tacc":
            return "TACC"
        default:
            return autopilotOn == true ? "AP" : nil
        }
    }

    /// Descriptive Chinese label for cluster view ("FSD 智能辅助驾驶" / "AP 自动辅助转向" / "TACC 巡航" / "人工驾驶").
    var autopilotDisplayLabel: String? {
        switch autopilotMode?.lowercased() {
        case "fsd":
            return "FSD 智驾"
        case "autosteer":
            return "AP 辅助转向"
        case "tacc":
            return "TACC 巡航"
        case "off":
            return "人工驾驶"
        default:
            if autopilotOn == true { return "AP 智驾" }
            if autopilotOn == false { return "人工驾驶" }
            return nil
        }
    }
}

struct TimedTelemetry: Codable, Equatable {
    let t: Double
    let data: VideoTelemetry
}

struct ClipTelemetryResponse: Codable {
    let clipId: String
    let hasTelemetry: Bool
    let durationSec: Double?
    let telemetry: VideoTelemetry?
    let timeline: [TimedTelemetry]?

    enum CodingKeys: String, CodingKey {
        case clipId = "clip_id"
        case hasTelemetry = "has_telemetry"
        case durationSec = "duration_sec"
        case telemetry
        case timeline
    }
}

struct Clip: Codable, Identifiable, Equatable {
    let id: String
    let eventId: String
    let eventType: EventType
    let camera: String
    let cameraLabel: String
    let startAt: Date
    let endAt: Date
    let durationSec: Int
    let size: Int64
    let codec: String
    let encrypted: Bool
    let status: String
    let triggerCamera: String?
    let eventAt: Date?
    let telemetry: VideoTelemetry?

    enum CodingKeys: String, CodingKey {
        case id
        case eventId = "event_id"
        case eventType = "event_type"
        case camera
        case cameraLabel = "camera_label"
        case startAt = "start_at"
        case endAt = "end_at"
        case durationSec = "duration_sec"
        case size
        case codec
        case encrypted
        case status
        case triggerCamera = "trigger_camera"
        case eventAt = "event_at"
        case telemetry
    }
}

struct EventSegment: Identifiable, Equatable {
    let id: String
    let startAt: Date
    let endAt: Date
    let clipsByCamera: [String: Clip]
    let containsTrigger: Bool

    private static let labelFmt: DateFormatter = {
        let df = DateFormatter()
        df.dateFormat = "HH:mm:ss"
        return df
    }()

    var label: String {
        Self.labelFmt.string(from: startAt)
    }
}

struct EventGroup: Codable, Identifiable, Equatable {
    let id: String
    let eventType: EventType
    let title: String
    let startAt: Date
    let endAt: Date
    let eventAt: Date?
    let clipCount: Int
    let cameras: [CameraInfo]
    let triggerCamera: String?
    let reason: String?
    let city: String?
    let hasTelemetry: Bool
    let telemetry: VideoTelemetry?
    let clips: [Clip]?

    enum CodingKeys: String, CodingKey {
        case id
        case eventType = "event_type"
        case title
        case startAt = "start_at"
        case endAt = "end_at"
        case eventAt = "event_at"
        case clipCount = "clip_count"
        case cameras
        case triggerCamera = "trigger_camera"
        case reason
        case city
        case hasTelemetry = "has_telemetry"
        case telemetry
        case clips
    }

    var orderedCameras: [CameraInfo] {
        CameraInfo.sorted(cameras)
    }

    var preferredCameraId: String {
        if let trig = triggerCamera, !trig.isEmpty, cameras.contains(where: { $0.id == trig }) {
            return trig
        }
        return orderedCameras.first?.id ?? "front"
    }

    /// Groups multi-minute clips (e.g. 3 minutes cached around a Sentry trigger) into aligned
    /// chronological 1-minute segments, marking which segment contains the exact event.json trigger.
    var segments: [EventSegment] {
        guard let clips, !clips.isEmpty else { return [] }
        let ready = clips.filter { $0.status == "ready" }
        let pool = ready.isEmpty ? clips : ready
        let sorted = pool.sorted { $0.startAt < $1.startAt }

        var buckets: [(startAt: Date, endAt: Date, map: [String: Clip])] = []
        for clip in sorted {
            if let idx = buckets.firstIndex(where: { abs($0.startAt.timeIntervalSince(clip.startAt)) <= 12 }) {
                if buckets[idx].map[clip.camera] == nil {
                    buckets[idx].map[clip.camera] = clip
                }
                if clip.startAt < buckets[idx].startAt { buckets[idx].startAt = clip.startAt }
                if clip.endAt > buckets[idx].endAt { buckets[idx].endAt = clip.endAt }
            } else {
                buckets.append((startAt: clip.startAt, endAt: clip.endAt, map: [clip.camera: clip]))
            }
        }

        let trigger = effectiveEventAt
        return buckets.enumerated().map { idx, b in
            let hasTrig: Bool
            if let trigger {
                hasTrig = trigger >= b.startAt.addingTimeInterval(-1) && trigger <= b.endAt.addingTimeInterval(2)
            } else {
                hasTrig = false
            }
            return EventSegment(
                id: "seg-\(idx)-\(Int(b.startAt.timeIntervalSince1970))",
                startAt: b.startAt,
                endAt: b.endAt,
                clipsByCamera: b.map,
                containsTrigger: hasTrig
            )
        }
    }

    var effectiveEventAt: Date? {
        eventAt ?? clips?.compactMap(\.eventAt).first
    }

    /// Selects the segment containing the sentry trigger (if known), else the segment closest to it, else newest.
    var defaultSegment: EventSegment? {
        let segs = segments
        guard !segs.isEmpty else { return nil }
        if let hit = segs.first(where: { $0.containsTrigger }) {
            return hit
        }
        if let trigger = effectiveEventAt {
            return segs.min { a, b in
                let midA = a.startAt.addingTimeInterval(a.endAt.timeIntervalSince(a.startAt) / 2)
                let midB = b.startAt.addingTimeInterval(b.endAt.timeIntervalSince(b.startAt) / 2)
                return abs(midA.timeIntervalSince(trigger)) < abs(midB.timeIntervalSince(trigger))
            }
        }
        return segs.last
    }

    func clip(for cameraId: String) -> Clip? {
        alignedClipsByCamera()[cameraId] ?? clips?.first(where: { $0.camera == cameraId && $0.status == "ready" }) ?? clips?.first(where: { $0.camera == cameraId })
    }

    /// Selects one ready clip per camera aligned to the trigger-containing minute (or newest minute).
    func alignedClipsByCamera() -> [String: Clip] {
        if let def = defaultSegment {
            return def.clipsByCamera
        }
        guard let clips, !clips.isEmpty else { return [:] }
        let ready = clips.filter { $0.status == "ready" }
        let pool = ready.isEmpty ? clips : ready
        guard let anchor = pool.map(\.startAt).max() else { return [:] }

        var result: [String: Clip] = [:]
        for cam in orderedCameras {
            let camClips = pool.filter { $0.camera == cam.id }
            if let aligned = camClips.min(by: { abs($0.startAt.timeIntervalSince(anchor)) < abs($1.startAt.timeIntervalSince(anchor)) }) {
                result[cam.id] = aligned
            }
        }
        return result
    }
}

struct EventsResponse: Codable {
    let events: [EventGroup]
    let count: Int
}

struct DeviceInfo: Codable {
    let deviceId: String
    let displayName: String
    let vehicleName: String
    let tailnetHostname: String?
    let tailnetIP: String?
    let localAddr: String?
    let lastSeen: Date
    let firmware: String
    let version: String
    let storageStatus: String
    let online: Bool

    enum CodingKeys: String, CodingKey {
        case deviceId = "device_id"
        case displayName = "display_name"
        case vehicleName = "vehicle_name"
        case tailnetHostname = "tailnet_hostname"
        case tailnetIP = "tailnet_ip"
        case localAddr = "local_addr"
        case lastSeen = "last_seen"
        case firmware
        case version
        case storageStatus = "storage_status"
        case online
    }
}

struct StorageStatus: Codable {
    let connected: Bool
    let mode: String
    let teslaCamFound: Bool
    let readable: Bool
    let totalBytes: UInt64
    let usedBytes: UInt64
    let freeBytes: UInt64
    let usedPercent: Double
    let spaceWarning: Bool
    let indexedClips: Int
    let indexedEvents: Int
    let unsupportedClips: Int
    let cameras: [CameraInfo]
    let lastScanAt: Date?
    let lastError: String?
    let nextAction: String?

    enum CodingKeys: String, CodingKey {
        case connected
        case mode
        case teslaCamFound = "teslacam_found"
        case readable
        case totalBytes = "total_bytes"
        case usedBytes = "used_bytes"
        case freeBytes = "free_bytes"
        case usedPercent = "used_percent"
        case spaceWarning = "space_warning"
        case indexedClips = "indexed_clips"
        case indexedEvents = "indexed_events"
        case unsupportedClips = "unsupported_clips"
        case cameras
        case lastScanAt = "last_scan_at"
        case lastError = "last_error"
        case nextAction = "next_action"
    }
}

enum LiveMode: String, Codable {
    case webrtc
    case rollingClip = "rolling_clip"
    case unsupported
}

struct LiveCapabilities: Codable {
    let supported: Bool
    let cameras: [CameraInfo]
    let cameraIds: [String]
    let mode: LiveMode
    let latencyClass: String
    let estimatedLagSec: Int
    let codecs: [String]
    let reason: String?

    enum CodingKeys: String, CodingKey {
        case supported
        case cameras
        case cameraIds = "camera_ids"
        case mode
        case latencyClass = "latency_class"
        case estimatedLagSec = "estimated_lag_sec"
        case codecs
        case reason
    }
}

struct LiveStreamTrack: Codable, Identifiable {
    var id: String { cameraId }
    let cameraId: String
    let label: String
    let streamUrl: String
    let clipId: String?
    let recordedAt: Date?
    let available: Bool

    enum CodingKeys: String, CodingKey {
        case cameraId = "camera_id"
        case label
        case streamUrl = "stream_url"
        case clipId = "clip_id"
        case recordedAt = "recorded_at"
        case available
    }
}

struct LiveSession: Codable {
    let sessionId: String
    let mode: LiveMode
    let estimatedLagSec: Int
    let createdAt: Date
    let expiresAt: Date
    let tracks: [LiveStreamTrack]
    let telemetry: VideoTelemetry?

    enum CodingKeys: String, CodingKey {
        case sessionId = "session_id"
        case mode
        case estimatedLagSec = "estimated_lag_sec"
        case createdAt = "created_at"
        case expiresAt = "expires_at"
        case tracks
        case telemetry
    }
}

struct PairingQRPayload: Codable {
    let v: Int
    let deviceId: String
    let vehicle: String
    let host: String?
    let ip: String?
    let port: Int
    let code: String

    enum CodingKeys: String, CodingKey {
        case v
        case deviceId = "device_id"
        case vehicle
        case host
        case ip
        case port
        case code
    }

    var preferredBaseURL: String? {
        let target = (ip?.isEmpty == false ? ip : host)
        guard let target, !target.isEmpty else { return nil }
        return "http://\(target):\(port)"
    }
}

struct DeviceCredential: Codable {
    let clientId: String
    let deviceName: String
    let token: String
    let gatewayDeviceId: String
    let vehicleName: String
    let tailnetHostname: String?
    let tailnetIP: String?
    let remotePort: Int
    let pairedAt: Date

    enum CodingKeys: String, CodingKey {
        case clientId = "client_id"
        case deviceName = "device_name"
        case token
        case gatewayDeviceId = "gateway_device_id"
        case vehicleName = "vehicle_name"
        case tailnetHostname = "tailnet_hostname"
        case tailnetIP = "tailnet_ip"
        case remotePort = "remote_port"
        case pairedAt = "paired_at"
    }
}

struct PairedGatewayConfig: Codable, Equatable {
    var baseURL: String
    var token: String
    var vehicleName: String
    var clientId: String
    var tailnetAddress: String
}

struct PairingDeepLink: Equatable {
    let baseURL: String
    let code: String

    /// Parses URLs of form:
    /// shaoying://pair?host=100.64.0.10&port=8080&code=8492-3107
    static func parse(_ url: URL) -> PairingDeepLink? {
        guard url.scheme?.lowercased() == "shaoying",
              url.host?.lowercased() == "pair",
              let comps = URLComponents(url: url, resolvingAgainstBaseURL: false),
              let items = comps.queryItems else {
            return nil
        }
        let dict = Dictionary(uniqueKeysWithValues: items.compactMap { item -> (String, String)? in
            guard let v = item.value, !v.isEmpty else { return nil }
            return (item.name.lowercased(), v)
        })
        guard let code = dict["code"], !code.isEmpty else { return nil }
        if let rawURL = dict["url"], !rawURL.isEmpty {
            return PairingDeepLink(baseURL: rawURL, code: code)
        }
        guard let host = dict["host"], !host.isEmpty else { return nil }
        let scheme = dict["scheme"] ?? "http"
        let port = dict["port"] ?? "8080"
        return PairingDeepLink(baseURL: "\(scheme)://\(host):\(port)", code: code)
    }
}

struct EventDeepLink: Equatable {
    let eventId: String

    /// Parses URLs of form:
    /// shaoying://event/<event_id> or shaoying://event?id=<event_id>
    static func parse(_ url: URL) -> EventDeepLink? {
        guard url.scheme?.lowercased() == "shaoying",
              url.host?.lowercased() == "event" else {
            return nil
        }
        let pathId = url.path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        if !pathId.isEmpty {
            return EventDeepLink(eventId: pathId)
        }
        if let comps = URLComponents(url: url, resolvingAgainstBaseURL: false),
           let id = comps.queryItems?.first(where: { $0.name.lowercased() == "id" || $0.name.lowercased() == "event_id" })?.value,
           !id.isEmpty {
            return EventDeepLink(eventId: id)
        }
        return nil
    }
}

struct PushRelayCredential: Codable, Equatable {
    let tokenId: String
    let pushToken: String
    let revokeSecret: String
    let relayURL: String
    let env: String
    let registeredAt: Date
}

struct PushRelayRegisterResponse: Codable {
    let tokenId: String
    let pushToken: String
    let revokeSecret: String
    let env: String

    enum CodingKeys: String, CodingKey {
        case tokenId = "token_id"
        case pushToken = "push_token"
        case revokeSecret = "revoke_secret"
        case env
    }
}

struct GatewayPushSubscription: Codable, Identifiable, Equatable {
    var id: String { clientId }
    let clientId: String
    let deviceName: String
    let relayURL: String
    let enabled: Bool
    let updatedAt: Date
    let lastPushAt: Date?
    let lastError: String?

    enum CodingKeys: String, CodingKey {
        case clientId = "client_id"
        case deviceName = "device_name"
        case relayURL = "relay_url"
        case enabled
        case updatedAt = "updated_at"
        case lastPushAt = "last_push_at"
        case lastError = "last_error"
    }
}

struct GatewayPushStatus: Codable, Equatable {
    let enabled: Bool
    let defaultRelayURL: String?
    let activeCount: Int
    let totalNotified: Int
    let lastPushAt: Date?
    let lastError: String?
    let subscriptions: [GatewayPushSubscription]

    enum CodingKeys: String, CodingKey {
        case enabled
        case defaultRelayURL = "default_relay_url"
        case activeCount = "active_count"
        case totalNotified = "total_notified"
        case lastPushAt = "last_push_at"
        case lastError = "last_error"
        case subscriptions
    }
}

struct PushTestResponse: Codable {
    let sent: Int
}

struct SimpleOKResponse: Codable {
    let ok: Bool
}
