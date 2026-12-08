import AVFoundation
import SwiftUI

struct LiveView: View {
    @EnvironmentObject private var store: GatewayStore
    @StateObject private var controller = MultiCameraPlaybackController()
    @State private var showFullscreen: Bool = false

    private var cameras: [CameraInfo] {
        store.availableCameras
    }

    /// Computes actual elapsed seconds since the latest clip finished recording (never hardcoded 18s).
    private var actualLagSeconds: Int? {
        if let rec = controller.baseRecordedAt {
            let clipEnd = rec.addingTimeInterval(max(10, min(60, controller.duration)))
            return max(0, Int(Date().timeIntervalSince(clipEnd)))
        }
        if let lag = store.liveCapabilities?.estimatedLagSec, lag > 0 {
            return lag
        }
        return nil
    }

    private func formatLagShort(_ sec: Int) -> String {
        if sec < 90 {
            return "约 \(max(5, sec))s 前"
        }
        let mins = sec / 60
        if mins < 60 {
            return "\(mins)分钟前"
        }
        let hrs = mins / 60
        let remMin = mins % 60
        if hrs < 24 {
            return remMin > 0 ? "\(hrs)小时\(remMin)分前" : "\(hrs)小时前"
        }
        return "\(hrs / 24)天前"
    }

    private var statusLabel: String {
        if !store.isOnline { return "设备离线" }
        guard let caps = store.liveCapabilities else { return "正在连接" }
        switch caps.mode {
        case .webrtc:
            return "实时预览"
        case .rollingClip:
            if let lag = actualLagSeconds {
                if lag < 120 {
                    return "近实时 · \(formatLagShort(lag))"
                }
                return "最近片段 · \(formatLagShort(lag))（暂无新录像）"
            }
            return "近实时回放"
        case .unsupported:
            return caps.reason ?? "当前固件不支持实时视频"
        }
    }

    private var badgeText: String? {
        guard store.isOnline, let caps = store.liveCapabilities, caps.supported else { return nil }
        if caps.mode == .webrtc { return "LIVE" }
        if let lag = actualLagSeconds {
            return formatLagShort(lag)
        }
        return nil
    }

    private var statusColor: Color {
        if !store.isOnline { return .red }
        switch store.liveCapabilities?.mode {
        case .webrtc: return .green
        case .rollingClip:
            if let lag = actualLagSeconds, lag >= 300 {
                return .secondary
            }
            return .orange
        default: return .red
        }
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                // Compact status strip + Single/Multi segmented toggle
                HStack(spacing: 8) {
                    HStack(spacing: 6) {
                        Circle()
                            .fill(statusColor)
                            .frame(width: 8, height: 8)
                        Text(statusLabel)
                            .font(.caption.weight(.medium))
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                        NetworkStatsPillView(
                            speedText: controller.downloadSpeedText ?? store.networkSpeedText,
                            speedBytesPerSec: controller.downloadSpeedText != nil ? controller.downloadBytesPerSec : store.networkSpeedBytesPerSec,
                            latencyMs: controller.latencyMs ?? store.networkLatencyMs,
                            latencyLabelOverride: controller.latencyText,
                            darkStyle: false,
                            showBackground: true
                        )
                    }
                    Spacer()
                    if controller.isMultiMode {
                        MultiStreamQualityMenu(
                            quality: Binding(
                                get: { controller.streamQuality },
                                set: { controller.setStreamQuality($0) }
                            )
                        )
                    }
                    Picker(
                        "布局",
                        selection: Binding(
                            get: { controller.isMultiMode },
                            set: { controller.setMultiMode($0) }
                        )
                    ) {
                        Text("多路").tag(true)
                        Text("单路").tag(false)
                    }
                    .pickerStyle(.segmented)
                    .frame(width: 108)
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 7)
                .background(Color(.systemGroupedBackground))

                // Maximized Full-Viewport Video Stage (fills entire remaining height!)
                GeometryReader { geo in
                    let isLandscape = geo.size.width > geo.size.height
                    ZStack(alignment: .center) {
                        Color.black

                        if controller.isMultiMode {
                            multiStage(size: geo.size, isLandscape: isLandscape)
                        } else {
                            singleStage
                        }

                        SyncBufferingBannerView(controller: controller)
                    }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .clipped()

                // Compact Live Dock (NO timeline scrubber; only real dynamic telemetry + camera switcher when needed)
                let showRealTelemetry = controller.currentTelemetry?.hasData == true
                if showRealTelemetry || !controller.isMultiMode {
                    VStack(spacing: 8) {
                        if showRealTelemetry {
                            TeslaCompactTelemetryStrip(telemetry: controller.currentTelemetry)
                        }

                        if !controller.isMultiMode {
                            ScrollView(.horizontal, showsIndicators: false) {
                                HStack(spacing: 7) {
                                    ForEach(cameras) { cam in
                                        let active = cam.id == controller.selectedCameraId
                                        Button {
                                            controller.selectCamera(cam.id)
                                        } label: {
                                            Text(cam.label)
                                                .font(.caption.weight(.semibold))
                                                .foregroundStyle(active ? .white : .primary)
                                                .padding(.horizontal, 11)
                                                .padding(.vertical, 6)
                                                .background(active ? Color.blue : Color(.systemBackground))
                                                .clipShape(Capsule())
                                        }
                                        .buttonStyle(.plain)
                                    }
                                }
                            }
                        }
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 8)
                    .background(Color(.systemGroupedBackground))
                }
            }
            .navigationTitle("实时画面")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItemGroup(placement: .topBarTrailing) {
                    Button {
                        Task { await store.refreshAll() }
                    } label: {
                        Image(systemName: "arrow.clockwise")
                    }
                    .accessibilityLabel("刷新实时画面")

                    Button {
                        showFullscreen = true
                    } label: {
                        Image(systemName: "arrow.up.left.and.arrow.down.right")
                    }
                    .accessibilityLabel("全屏观看")
                }
            }
            .fullScreenCover(isPresented: $showFullscreen) {
                FullscreenCameraViewer(
                    title: "实时画面",
                    badgeText: badgeText,
                    showLiveDot: store.liveCapabilities?.mode == .webrtc,
                    controller: controller,
                    showTimelineControls: false
                )
            }
            .onAppear {
                guard store.selectedTab == .live || showFullscreen else { return }
                applyJumpPreferences()
                syncControllerFromSession(preservePosition: false, autoPlay: true)
            }
            .onChange(of: store.selectedTab) { _, newTab in
                if newTab == .live {
                    applyJumpPreferences()
                    syncControllerFromSession(preservePosition: false, autoPlay: true)
                } else if !showFullscreen {
                    // Release all 6 HTTP/1.1 connections immediately so Overview / EventDetailView never starve!
                    controller.teardown()
                }
            }
            .onChange(of: store.liveSession?.sessionId) { _, _ in
                guard store.selectedTab == .live || showFullscreen else { return }
                syncControllerFromSession(preservePosition: false, autoPlay: controller.isPlaying)
            }
            .onChange(of: store.livePreferredCameraId) { _, _ in
                guard store.selectedTab == .live || showFullscreen else { return }
                applyJumpPreferences()
            }
            .onChange(of: store.livePreferMulti) { _, _ in
                guard store.selectedTab == .live || showFullscreen else { return }
                applyJumpPreferences()
            }
            .onChange(of: controller.streamQuality) { _, newVal in
                if store.multiStreamQuality != newVal {
                    store.multiStreamQuality = newVal
                }
            }
            .onChange(of: store.multiStreamQuality) { _, newVal in
                controller.setStreamQuality(newVal)
            }
            .onDisappear {
                if !showFullscreen {
                    controller.teardown()
                }
            }
            .task {
                // Periodically refresh live session ONLY while Live tab is visible.
                while !Task.isCancelled {
                    try? await Task.sleep(nanoseconds: 35_000_000_000)
                    guard !Task.isCancelled else { break }
                    if store.selectedTab == .live || showFullscreen {
                        await store.refreshAll()
                    }
                }
            }
        }
    }

    @ViewBuilder
    private func multiStage(size: CGSize, isLandscape: Bool) -> some View {
        if controller.streamQuality == .smart && controller.channels.count > 1 {
            SmartFocusMultiStageView(
                controller: controller,
                size: size,
                isLandscape: isLandscape,
                badgeText: badgeText,
                showLiveDot: store.liveCapabilities?.mode == .webrtc,
                showTelemetryHUD: true,
                showTopTimestamp: true
            )
        } else {
            let count = max(1, controller.channels.count)
            let colCount = isLandscape ? (count > 4 ? 3 : 2) : 2
            let rowCount = Int(ceil(Double(count) / Double(colCount)))
            let spacing: CGFloat = 2
            let tileW = max(80, (size.width - CGFloat(colCount - 1) * spacing) / CGFloat(colCount))
            let tileH = max(70, (size.height - CGFloat(rowCount - 1) * spacing) / CGFloat(rowCount))
            let cols = Array(repeating: GridItem(.flexible(), spacing: spacing), count: colCount)
            let tileTS = controller.formattedWallTime(compact: true, full: false)

            LazyVGrid(columns: cols, spacing: spacing) {
                ForEach(controller.channels) { ch in
                    Button {
                        controller.selectCamera(ch.id)
                        controller.setMultiMode(false)
                    } label: {
                        SyncedCameraTileView(
                            label: ch.label,
                            player: controller.player(for: ch.id),
                            timestampText: tileTS,
                            badgeText: ch.id == "front" ? badgeText : nil,
                            showLiveDot: store.liveCapabilities?.mode == .webrtc,
                            playbackState: controller.state(for: ch.id),
                            onRetry: { controller.retryChannel(ch.id) },
                            videoGravity: .resizeAspectFill,
                            cornerRadius: 2
                        )
                        .frame(width: tileW, height: tileH)
                    }
                    .buttonStyle(.plain)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    private var singleStage: some View {
        ZStack(alignment: .top) {
            if let ch = controller.activeChannel, let p = controller.player(for: ch.id) {
                ZStack {
                    AVPlayerLayerRepresentable(player: p, videoGravity: .resizeAspect)
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                    if case .failed(let msg) = controller.state(for: ch.id) {
                        Button {
                            controller.retryChannel(ch.id)
                        } label: {
                            Label("\(msg) · 点击重试", systemImage: "arrow.clockwise")
                                .font(.footnote.weight(.medium))
                                .foregroundStyle(.white)
                                .padding(.horizontal, 14)
                                .padding(.vertical, 8)
                                .background(Color.black.opacity(0.72))
                                .clipShape(Capsule())
                        }
                    }
                }
            } else {
                VStack(spacing: 8) {
                    Image(systemName: "video.slash")
                        .font(.system(size: 28))
                        .foregroundStyle(.white.opacity(0.4))
                    Text("等待最新录像片段")
                        .font(.footnote)
                        .foregroundStyle(.white.opacity(0.6))
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            }

            VStack(spacing: 6) {
                HStack {
                    if let ts = controller.formattedWallTime(compact: false, full: true) {
                        Text(ts)
                            .font(.system(size: 11, weight: .medium, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(.white)
                            .padding(.horizontal, 8)
                            .padding(.vertical, 3.5)
                            .background(Color.black.opacity(0.62))
                            .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                    }
                    Spacer()
                    Button("多路同看") {
                        controller.setMultiMode(true)
                    }
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.white)
                    .padding(.horizontal, 10)
                    .padding(.vertical, 5)
                    .background(Color.black.opacity(0.62))
                    .clipShape(Capsule())
                }
                .padding(.horizontal, 10)
                .padding(.top, 10)

                TeslaVideoHUDView(telemetry: controller.currentTelemetry)
            }
        }
    }

    private func applyJumpPreferences() {
        controller.setMultiMode(store.livePreferMulti)
        if let cam = store.livePreferredCameraId {
            controller.selectCamera(cam)
        }
    }

    private func syncControllerFromSession(preservePosition: Bool, autoPlay: Bool) {
        let channels = cameras.map { cam -> PlaybackChannel in
            let track = store.liveSession?.tracks.first(where: { $0.cameraId == cam.id })
            // Use clip-specific streamURL when clipId is known so AVPlayer caches & refreshes cleanly on new clips.
            let fullURL: URL?
            let previewURL: URL?
            if let clipId = track?.clipId, !clipId.isEmpty {
                fullURL = store.client?.streamURL(forClipId: clipId)
                previewURL = store.client?.streamURL(forClipId: clipId, quality: "preview")
            } else {
                fullURL = track.flatMap { store.client?.resolveTrackURL($0) }
                previewURL = fullURL
            }
            return PlaybackChannel(
                id: cam.id,
                label: cam.label,
                streamURL: fullURL,
                previewStreamURL: previewURL,
                clipId: track?.clipId,
                recordedAt: track?.recordedAt,
                isTrigger: false
            )
        }
        controller.onClipEnded = { [weak store] in
            Task { await store?.refreshAll() }
        }
        // Never fall back to unrelated past event telemetry on LiveView:
        // show real dynamic SEI telemetry ONLY when the active live clip contains SEI frames.
        controller.configure(
            channels: channels,
            client: store.client,
            fallbackTelemetry: nil,
            loop: true,
            preservePosition: preservePosition,
            autoPlay: autoPlay,
            streamQuality: store.multiStreamQuality
        )
    }
}
