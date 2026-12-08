import Foundation
import SwiftUI
import UIKit

@MainActor
final class GatewayStore: ObservableObject {
    @Published var pairedConfig: PairedGatewayConfig?
    @Published var device: DeviceInfo?
    @Published var storage: StorageStatus?
    @Published var events: [EventGroup] = []
    @Published var liveCapabilities: LiveCapabilities?
    @Published var liveSession: LiveSession?
    @Published var pushStatus: GatewayPushStatus?
    @Published var isOnline: Bool = false
    @Published var isLoading: Bool = false
    @Published var errorMessage: String?
    @Published var selectedTab: RootTab = .overview
    @Published var livePreferredCameraId: String?
    @Published var livePreferMulti: Bool = true
    @Published var multiStreamQuality: MultiStreamQuality {
        didSet {
            UserDefaults.standard.set(multiStreamQuality.rawValue, forKey: Self.multiQualityKey)
        }
    }
    @Published var deepLinkBanner: String?
    @Published var pendingEventId: String?
    @Published var networkSpeedBytesPerSec: Double = 0
    @Published var networkSpeedText: String = "0 KB/s"
    @Published var networkLatencyMs: Int? = nil

    private static let multiQualityKey = "shaoying.multi_stream_quality.v2"
    private var lastSyncedPushToken: String?
    private var networkSpeedSampler = NetworkInterfaceSpeedSampler()
    private var smoothedNetworkSpeedBps: Double = 0

    init() {
        self.pairedConfig = CredentialVault.load()
        if let raw = UserDefaults.standard.string(forKey: Self.multiQualityKey),
           let q = MultiStreamQuality(rawValue: raw) {
            self.multiStreamQuality = q
        } else {
            self.multiStreamQuality = .smart
        }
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
        return nil
    }

    var vehicleTitle: String {
        let raw = (device?.vehicleName ?? pairedConfig?.vehicleName ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let placeholders: Set<String> = ["", "车库里的 Model Y", "我的 Tesla", "Tesla"]
        if placeholders.contains(raw) {
            return "哨影"
        }
        return raw
    }

    func refreshAll() async {
        guard let client else { return }
        // Detach the network refresh from SwiftUI ScrollView `.refreshable` task cancellation
        // so releasing pull-to-refresh never falsely flips the gateway to offline.
        await Task { @MainActor in
            await self.performRefresh(client: client)
        }.value
    }

    /// Runs while the app is foregrounded and paired: samples downstream network speed every 1s
    /// and probes gateway HTTP RTT latency every 3s without blocking UI or video playback.
    func runNetworkMonitorLoop() async {
        networkSpeedSampler.reset()
        smoothedNetworkSpeedBps = 0
        var tick = 0
        var isProbingLatency = false

        while !Task.isCancelled {
            let now = Date()
            let instantBps = networkSpeedSampler.sampleBytesPerSec(now: now)
            if smoothedNetworkSpeedBps <= 0 {
                smoothedNetworkSpeedBps = instantBps
            } else {
                smoothedNetworkSpeedBps = instantBps * 0.65 + smoothedNetworkSpeedBps * 0.35
            }
            let clamped = smoothedNetworkSpeedBps < 512 ? 0 : smoothedNetworkSpeedBps
            let formatted = MultiCameraPlaybackController.formatSpeed(clamped)
            if abs(networkSpeedBytesPerSec - clamped) >= 512 || networkSpeedText != formatted {
                networkSpeedBytesPerSec = clamped
                networkSpeedText = formatted
            }

            if tick % 3 == 0, !isProbingLatency, let activeClient = self.client {
                isProbingLatency = true
                Task { @MainActor [weak self] in
                    let ms = await activeClient.measureLatencyMs(timeoutSec: 3.5)
                    guard let self else { return }
                    if self.networkLatencyMs != ms {
                        self.networkLatencyMs = ms
                    }
                    isProbingLatency = false
                }
            }

            tick += 1
            try? await Task.sleep(nanoseconds: 1_000_000_000)
        }
    }

    private func performRefresh(client: GatewayClient) async {
        isLoading = true
        defer { isLoading = false }
        do {
            let dev = try await client.fetchDevice()
            self.device = dev
            self.isOnline = dev.online
            self.errorMessage = nil

            async let stReq: StorageStatus? = try? await client.fetchStorage()
            async let evReq: [EventGroup]? = try? await client.fetchEvents()
            async let liveReq: LiveCapabilities? = try? await client.fetchLiveCapabilities()
            async let pushReq: GatewayPushStatus? = try? await client.fetchPushStatus()

            let (st, evs, caps, push) = await (stReq, evReq, liveReq, pushReq)
            if let st { self.storage = st }
            if let evs { self.events = evs }
            if let caps {
                self.liveCapabilities = caps
                if caps.supported {
                    self.liveSession = try? await client.startLiveSession(cameraIds: caps.cameraIds)
                } else {
                    self.liveSession = nil
                }
            }
            if let push { self.pushStatus = push }
            await syncPushSubscriptionIfNeeded()
        } catch is CancellationError {
            return
        } catch {
            self.isOnline = false
            self.errorMessage = error.localizedDescription
        }
    }

    func syncPushSubscriptionIfNeeded(force: Bool = false) async {
        guard let client,
              let cred = PushNotificationManager.shared.relayCredential else {
            return
        }
        if !force && lastSyncedPushToken == cred.pushToken {
            return
        }
        do {
            let status = try await client.registerPush(
                pushToken: cred.pushToken,
                relayURL: cred.relayURL,
                deviceName: UIDevice.current.name
            )
            self.pushStatus = status
            self.lastSyncedPushToken = cred.pushToken
            PushNotificationManager.shared.statusMessage = "已同步推送令牌到 F50 网关"
            PushNotificationManager.shared.lastError = nil
        } catch {
            PushNotificationManager.shared.lastError = "同步到网关失败：\(error.localizedDescription)"
        }
    }

    func sendTestPush() async throws -> Int {
        guard let client else { throw GatewayError.offline }
        let sent = try await client.sendTestPush()
        self.pushStatus = try? await client.fetchPushStatus()
        return sent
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
        self.lastSyncedPushToken = nil
        await refreshAll()
        await syncPushSubscriptionIfNeeded(force: true)
    }

    func unpair() {
        let currentClient = self.client
        Task {
            try? await currentClient?.unregisterPush()
        }
        CredentialVault.clear()
        pairedConfig = nil
        device = nil
        storage = nil
        events = []
        liveCapabilities = nil
        liveSession = nil
        pushStatus = nil
        lastSyncedPushToken = nil
        isOnline = false
        errorMessage = nil
        networkSpeedBytesPerSec = 0
        networkSpeedText = "0 KB/s"
        networkLatencyMs = nil
        networkSpeedSampler.reset()
        smoothedNetworkSpeedBps = 0
    }

    func jumpToLive(cameraId: String?, multi: Bool) {
        livePreferredCameraId = cameraId
        livePreferMulti = multi
        selectedTab = .live
    }

    func openEvent(id: String) {
        guard !id.isEmpty else { return }
        selectedTab = .events
        pendingEventId = id
    }

    func handleIncomingURL(_ url: URL, deviceName: String) async {
        if let eventLink = EventDeepLink.parse(url) {
            openEvent(id: eventLink.eventId)
            return
        }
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
