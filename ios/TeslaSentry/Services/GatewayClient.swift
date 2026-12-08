import Foundation
import Security

enum GatewayError: LocalizedError {
    case invalidURL
    case unauthorized
    case serverMessage(String)
    case offline

    var errorDescription: String? {
        switch self {
        case .invalidURL: return "网关地址格式无效"
        case .unauthorized: return "设备授权已失效，请重新配对"
        case .serverMessage(let msg): return msg
        case .offline: return "设备离线，请确认网络连接状态"
        }
    }
}

struct APIErrorEnvelope: Codable {
    struct Body: Codable {
        let code: String
        let message: String
    }
    let error: Body
}

final class GatewayClient {
    let baseURL: URL
    let token: String?
    private let session: URLSession
    private let decoder: JSONDecoder

    init(baseURLString: String, token: String? = nil, session: URLSession = .shared) throws {
        let trimmed = baseURLString.trimmingCharacters(in: .whitespacesAndNewlines).trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        let normalized = trimmed.hasPrefix("http://") || trimmed.hasPrefix("https://") ? trimmed : "http://\(trimmed)"
        guard let url = URL(string: normalized) else { throw GatewayError.invalidURL }
        self.baseURL = url
        self.token = token
        self.session = session

        let dec = JSONDecoder()
        dec.dateDecodingStrategy = .custom { decoder in
            let container = try decoder.singleValueContainer()
            let str = try container.decode(String.self)
            let isoFrac = ISO8601DateFormatter()
            isoFrac.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            if let d = isoFrac.date(from: str) { return d }
            let iso = ISO8601DateFormatter()
            iso.formatOptions = [.withInternetDateTime]
            if let d = iso.date(from: str) { return d }
            throw DecodingError.dataCorruptedError(in: container, debugDescription: "Invalid ISO8601 date: \(str)")
        }
        self.decoder = dec
    }

    func fetchDevice() async throws -> DeviceInfo {
        try await request(path: "/api/v1/device")
    }

    /// Measures real-time HTTP round-trip latency (ms) against the lightweight in-memory /api/v1/health endpoint.
    func measureLatencyMs(timeoutSec: TimeInterval = 4.0) async -> Int? {
        let url = baseURL.appendingPathComponent("/api/v1/health")
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeoutSec)
        req.httpMethod = "GET"
        let start = CFAbsoluteTimeGetCurrent()
        do {
            let (_, resp) = try await session.data(for: req)
            guard let http = resp as? HTTPURLResponse, (200...299).contains(http.statusCode) else {
                return nil
            }
            let elapsedMs = (CFAbsoluteTimeGetCurrent() - start) * 1000.0
            return max(1, Int(elapsedMs.rounded()))
        } catch {
            return nil
        }
    }

    func fetchStorage() async throws -> StorageStatus {
        try await request(path: "/api/v1/storage")
    }

    func fetchEvents(type: EventType? = nil) async throws -> [EventGroup] {
        var query = ""
        if let type {
            query = "?event_type=\(type.rawValue)"
        }
        let resp: EventsResponse = try await request(path: "/api/v1/events\(query)")
        return resp.events
    }

    func fetchEvent(id: String) async throws -> EventGroup {
        let escaped = id.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? id
        return try await request(path: "/api/v1/events/\(escaped)")
    }

    func fetchClipTelemetry(clipId: String) async throws -> ClipTelemetryResponse {
        let escaped = clipId.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? clipId
        return try await request(path: "/api/v1/clips/\(escaped)/telemetry")
    }

    func registerPush(pushToken: String, relayURL: String, deviceName: String) async throws -> GatewayPushStatus {
        struct Req: Encodable {
            let push_token: String
            let relay_url: String
            let device_name: String
            let enabled: Bool
        }
        return try await request(
            path: "/api/v1/push/register",
            method: "POST",
            body: Req(push_token: pushToken, relay_url: relayURL, device_name: deviceName, enabled: true)
        )
    }

    func unregisterPush() async throws {
        struct Empty: Encodable {}
        let _: SimpleOKResponse = try await request(path: "/api/v1/push/unregister", method: "POST", body: Empty())
    }

    func fetchPushStatus() async throws -> GatewayPushStatus {
        try await request(path: "/api/v1/push/status")
    }

    func sendTestPush() async throws -> Int {
        let resp: PushTestResponse = try await request(path: "/api/v1/push/test", method: "POST")
        return resp.sent
    }

    func fetchLiveCapabilities() async throws -> LiveCapabilities {
        try await request(path: "/api/v1/live/capabilities")
    }

    func startLiveSession(cameraIds: [String] = [], quality: String = "preview") async throws -> LiveSession {
        struct Req: Encodable {
            let camera_ids: [String]
            let quality: String
        }
        return try await request(path: "/api/v1/live/session", method: "POST", body: Req(camera_ids: cameraIds, quality: quality))
    }

    func claimPairingCode(code: String, deviceName: String) async throws -> DeviceCredential {
        struct Req: Encodable {
            let code: String
            let device_name: String
        }
        return try await request(path: "/api/v1/pair/claim", method: "POST", body: Req(code: code, device_name: deviceName))
    }

    func streamURL(forClipId clipId: String, quality: String? = nil) -> URL? {
        var comps = URLComponents(url: baseURL.appendingPathComponent("/api/v1/clips/\(clipId)/stream"), resolvingAgainstBaseURL: false)
        var items: [URLQueryItem] = []
        if let token, !token.isEmpty {
            items.append(URLQueryItem(name: "token", value: token))
        }
        if let quality, !quality.isEmpty {
            items.append(URLQueryItem(name: "quality", value: quality))
        }
        if !items.isEmpty {
            comps?.queryItems = items
        }
        return comps?.url
    }

    func downloadURL(forClipId clipId: String) -> URL? {
        var comps = URLComponents(url: baseURL.appendingPathComponent("/api/v1/clips/\(clipId)/download"), resolvingAgainstBaseURL: false)
        if let token, !token.isEmpty {
            comps?.queryItems = [URLQueryItem(name: "token", value: token)]
        }
        return comps?.url
    }

    func resolveTrackURL(_ track: LiveStreamTrack) -> URL? {
        if track.streamUrl.hasPrefix("http://") || track.streamUrl.hasPrefix("https://") {
            return URL(string: track.streamUrl)
        }
        var comps = URLComponents(url: baseURL.appendingPathComponent(track.streamUrl), resolvingAgainstBaseURL: false)
        if let token, !token.isEmpty {
            comps?.queryItems = [URLQueryItem(name: "token", value: token)]
        }
        return comps?.url
    }

    private func request<T: Decodable>(path: String, method: String = "GET", body: Encodable? = nil) async throws -> T {
        guard let url = URL(string: baseURL.absoluteString + path) else {
            throw GatewayError.invalidURL
        }
        var req = URLRequest(url: url, timeoutInterval: 10)
        req.httpMethod = method
        if let token, !token.isEmpty {
            req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        }
        if let body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONEncoder().encode(AnyEncodable(body))
        }
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await session.data(for: req)
        } catch is CancellationError {
            throw CancellationError()
        } catch let urlErr as URLError where urlErr.code == .cancelled {
            throw CancellationError()
        } catch {
            throw GatewayError.offline
        }
        guard let http = response as? HTTPURLResponse else {
            throw GatewayError.offline
        }
        if http.statusCode == 401 {
            throw GatewayError.unauthorized
        }
        if !(200..<300).contains(http.statusCode) {
            if let env = try? decoder.decode(APIErrorEnvelope.self, from: data) {
                throw GatewayError.serverMessage(env.error.message)
            }
            throw GatewayError.serverMessage("服务返回异常状态（\(http.statusCode)）")
        }
        return try decoder.decode(T.self, from: data)
    }
}

private struct AnyEncodable: Encodable {
    private let encodeClosure: (Encoder) throws -> Void
    init(_ value: Encodable) {
        self.encodeClosure = value.encode(to:)
    }
    func encode(to encoder: Encoder) throws {
        try encodeClosure(encoder)
    }
}

enum CredentialVault {
    private static let service = "com.lzytaro.teslasentry.gateway"
    private static let account = "paired-gateway-v1"

    static func save(_ config: PairedGatewayConfig) {
        guard let data = try? JSONEncoder().encode(config) else { return }
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
        var add = query
        add[kSecValueData as String] = data
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
        SecItemAdd(add as CFDictionary, nil)
    }

    static func load() -> PairedGatewayConfig? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var result: AnyObject?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data else {
            return nil
        }
        return try? JSONDecoder().decode(PairedGatewayConfig.self, from: data)
    }

    static func clear() {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
    }
}
