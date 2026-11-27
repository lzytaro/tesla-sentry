import Foundation
import SwiftUI

@MainActor
final class GatewayStore: ObservableObject {
    @Published var pairedConfig: PairedGatewayConfig?
    @Published var device: DeviceInfo?
    @Published var storage: StorageStatus?
    @Published var events: [EventGroup] = []
    @Published var liveCapabilities: LiveCapabilities?
    @Published var liveSession: LiveSession?
    @Published var isOnline: Bool = false
    @Published var isLoading: Bool = false
    @Published var errorMessage: String?
    @Published var selectedTab: RootTab = .overview
    @Published var livePreferredCameraId: String?
    @Published var livePreferMulti: Bool = true
    @Published var deepLinkBanner: String?

    init() {
        self.pairedConfig = CredentialVault.load()
    }

    var client: GatewayClient? {
        guard let cfg = pairedConfig else { return nil }
        return try? GatewayClient(baseURLString: cfg.baseURL, token: cfg.token)
    }

    var availableCameras: [CameraInfo] {
        if let caps = liveCapabilities, !caps.cameras.isEmpty {
            return CameraInfo.sorted(caps.cameras)
        }
        if let st = storage, !st.cameras.isEmpty {
            return CameraInfo.sorted(st.cameras)
        }
        return CameraInfo.defaultFour
    }

    var latestTelemetry: VideoTelemetry? {
        if let t = liveSession?.telemetry, t.hasData {
            return t
        }
        if let first = events.first(where: { $0.hasTelemetry }), let t = first.telemetry, t.hasData {
            return t
        }
        return nil
    }

    var vehicleTitle: String {
        device?.vehicleName ?? pairedConfig?.vehicleName ?? "我的 Tesla"
    }

    func refreshAll() async {
        guard let client else { return }
        isLoading = true
        defer { isLoading = false }
        do {
            async let devReq = client.fetchDevice()
            async let stReq = client.fetchStorage()
            async let evReq = client.fetchEvents()
            async let liveReq = client.fetchLiveCapabilities()

            let (dev, st, evs, caps) = try await (devReq, stReq, evReq, liveReq)
            self.device = dev
            self.storage = st
            self.events = evs
            self.liveCapabilities = caps
            self.isOnline = dev.online
            self.errorMessage = nil

            if caps.supported {
                self.liveSession = try? await client.startLiveSession(cameraIds: caps.cameraIds)
            } else {
                self.liveSession = nil
            }
        } catch {
            self.isOnline = false
            self.errorMessage = error.localizedDescription
        }
    }

    func pair(baseURL: String, code: String, deviceName: String) async throws {
        let tempClient = try GatewayClient(baseURLString: baseURL)
        let cred = try await tempClient.claimPairingCode(code: code, deviceName: deviceName)
        let targetAddr: String
        if let ip = cred.tailnetIP, !ip.isEmpty {
            targetAddr = "http://\(ip):\(cred.remotePort)"
        } else if let host = cred.tailnetHostname, !host.isEmpty {
            targetAddr = "http://\(host):\(cred.remotePort)"
        } else {
            targetAddr = baseURL
        }
        let cfg = PairedGatewayConfig(
            baseURL: targetAddr,
            token: cred.token,
            vehicleName: cred.vehicleName,
            clientId: cred.clientId,
            tailnetAddress: cred.tailnetIP ?? cred.tailnetHostname ?? baseURL
        )
        CredentialVault.save(cfg)
        self.pairedConfig = cfg
        await refreshAll()
    }

    func unpair() {
        CredentialVault.clear()
        pairedConfig = nil
        device = nil
        storage = nil
        events = []
        liveCapabilities = nil
        liveSession = nil
        isOnline = false
        errorMessage = nil
    }

    func jumpToLive(cameraId: String?, multi: Bool) {
        livePreferredCameraId = cameraId
        livePreferMulti = multi
        selectedTab = .live
    }

    func handleIncomingURL(_ url: URL, deviceName: String) async {
        guard let link = PairingDeepLink.parse(url) else { return }
        deepLinkBanner = "正在自动配对网关..."
        do {
            try await pair(baseURL: link.baseURL, code: link.code, deviceName: deviceName)
            selectedTab = .overview
            deepLinkBanner = "已自动完成配对"
            try? await Task.sleep(nanoseconds: 2_200_000_000)
            deepLinkBanner = nil
        } catch {
            deepLinkBanner = "自动配对失败：\(error.localizedDescription)"
            try? await Task.sleep(nanoseconds: 3_500_000_000)
            deepLinkBanner = nil
        }
    }
}

enum RootTab: Hashable {
    case overview
    case events
    case live
    case device
}
