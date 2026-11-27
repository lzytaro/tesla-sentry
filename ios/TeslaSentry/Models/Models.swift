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
        case telemetry
    }
}

struct EventGroup: Codable, Identifiable, Equatable {
    let id: String
    let eventType: EventType
    let title: String
    let startAt: Date
    let endAt: Date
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

    func clip(for cameraId: String) -> Clip? {
        clips?.first(where: { $0.camera == cameraId })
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
    let available: Bool

    enum CodingKeys: String, CodingKey {
        case cameraId = "camera_id"
        case label
        case streamUrl = "stream_url"
        case clipId = "clip_id"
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
