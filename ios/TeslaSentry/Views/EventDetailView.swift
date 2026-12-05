import AVFoundation
import SwiftUI

struct EventDetailView: View {
    @EnvironmentObject private var store: GatewayStore
    @Environment(\.dismiss) private var dismiss

    let event: EventGroup

    @StateObject private var controller = MultiCameraPlaybackController()
    @State private var showFullscreen: Bool = false
    @State private var selectedSegmentId: String? = nil

    private var activeSegment: EventSegment? {
        let segs = event.segments
        if let sid = selectedSegmentId, let match = segs.first(where: { $0.id == sid }) {
            return match
        }
        return event.defaultSegment ?? segs.last
    }

    private var activeClip: Clip? {
        if let seg = activeSegment, let c = seg.clipsByCamera[controller.selectedCameraId] {
            return c
        }
        return event.clip(for: controller.selectedCameraId) ?? event.clips?.first
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                // Full-viewport maximized video stage (adapts dynamically to portrait / landscape & 4 / 6 cameras)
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

                // Compact Bottom Control Dock (always visible, zero scroll required!)
                VStack(spacing: 8) {
                    TeslaCompactTelemetryStrip(telemetry: controller.currentTelemetry)

                    // Multi-minute segment selector (when a Sentry/Saved event has multiple 1-min segments)
                    let segs = event.segments
                    if segs.count > 1 {
                        ScrollView(.horizontal, showsIndicators: false) {
                            HStack(spacing: 6) {
                                ForEach(segs) { seg in
                                    let isCurrent = seg.id == activeSegment?.id
                                    Button {
                                        selectedSegmentId = seg.id
                                        configureController(for: seg)
                                    } label: {
                                        HStack(spacing: 4) {
                                            if seg.containsTrigger {
                                                Circle()
                                                    .fill(isCurrent ? Color.white : Color.red)
                                                    .frame(width: 6, height: 6)
                                            }
                                            Text(seg.containsTrigger ? "\(seg.label) 事件" : seg.label)
                                                .font(.system(size: 11, weight: .semibold, design: .monospaced))
                                                .monospacedDigit()
                                        }
                                        .foregroundStyle(isCurrent ? .white : (seg.containsTrigger ? .red : .secondary))
                                        .padding(.horizontal, 9)
                                        .padding(.vertical, 4.5)
                                        .background(
                                            isCurrent
                                                ? (seg.containsTrigger ? Color.red : Color.blue)
                                                : (seg.containsTrigger ? Color.red.opacity(0.10) : Color(.systemBackground))
                                        )
                                        .clipShape(Capsule())
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                        }
                    }

                    // Horizontal camera selector strip + multi-view quality switch
                    HStack(spacing: 8) {
                        ScrollView(.horizontal, showsIndicators: false) {
                            HStack(spacing: 7) {
                                ForEach(event.orderedCameras) { cam in
                                    let isSmartMulti = controller.isMultiMode && controller.streamQuality == .smart
                                    let isSelected = (!controller.isMultiMode || isSmartMulti) && cam.id == controller.selectedCameraId
                                    let isTrigger = event.eventType == .sentry && cam.id == event.triggerCamera
                                    Button {
                                        if isSmartMulti {
                                            if cam.id == controller.selectedCameraId {
                                                controller.setMultiMode(false)
                                            } else {
                                                controller.selectCamera(cam.id)
                                            }
                                        } else {
                                            controller.selectCamera(cam.id)
                                            controller.setMultiMode(false)
                                        }
                                    } label: {
                                        HStack(spacing: 5) {
                                            if isTrigger {
                                                Circle()
                                                    .fill(isSelected ? Color.white.opacity(0.9) : Color.red)
                                                    .frame(width: 6, height: 6)
                                            }
                                            Text(cam.label)
                                                .font(.caption.weight(.semibold))
                                        }
                                        .foregroundStyle(isSelected ? .white : .primary)
                                        .padding(.horizontal, 11)
                                        .padding(.vertical, 6)
                                        .background(isSelected ? Color.blue : Color(.systemBackground))
                                        .clipShape(Capsule())
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                        }

                        if controller.isMultiMode {
                            MultiStreamQualityMenu(
                                quality: Binding(
                                    get: { controller.streamQuality },
                                    set: { controller.setStreamQuality($0) }
                                )
                            )
                        }
                    }

                    PlaybackControlBar(
                        controller: controller,
                        darkStyle: false,
                        trailingButton: shareTrailingButton
                    )
                }
                .padding(.horizontal, 10)
                .padding(.vertical, 8)
                .background(Color(.systemGroupedBackground))
            }
            .background(Color.black)
            .navigationTitle(event.title)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button(controller.isMultiMode ? "单路" : "多路") {
                        controller.setMultiMode(!controller.isMultiMode)
                    }
                }
                ToolbarItemGroup(placement: .topBarTrailing) {
                    Button {
                        showFullscreen = true
                    } label: {
                        Image(systemName: "arrow.up.left.and.arrow.down.right")
                    }
                    .accessibilityLabel("全屏播放")
                    Button("完成") { dismiss() }
                }
            }
            .fullScreenCover(isPresented: $showFullscreen) {
                FullscreenCameraViewer(
                    title: event.title,
                    badgeText: nil,
                    showLiveDot: false,
                    controller: controller
                )
            }
            .onAppear {
                controller.selectedCameraId = event.preferredCameraId
                controller.isMultiMode = event.orderedCameras.count > 1
                let defSeg = event.defaultSegment
                selectedSegmentId = defSeg?.id
                configureController(for: defSeg)
            }
            .onDisappear {
                if !showFullscreen {
                    controller.teardown()
                }
            }
            .onChange(of: controller.streamQuality) { _, newVal in
                if store.multiStreamQuality != newVal {
                    store.multiStreamQuality = newVal
                }
            }
            .onChange(of: store.multiStreamQuality) { _, newVal in
                controller.setStreamQuality(newVal)
            }
        }
    }

    private var shareTrailingButton: AnyView? {
        guard let clip = activeClip, let dlURL = store.client?.downloadURL(forClipId: clip.id) else {
            return nil
        }
        return AnyView(
            ShareLink(item: dlURL) {
                Image(systemName: "square.and.arrow.up")
                    .font(.system(size: 16, weight: .medium))
                    .foregroundStyle(.blue)
                    .frame(width: 34, height: 34)
                    .background(Color(.secondarySystemBackground))
                    .clipShape(Circle())
            }
        )
    }

    @ViewBuilder
    private func multiStage(size: CGSize, isLandscape: Bool) -> some View {
        if controller.streamQuality == .smart && controller.channels.count > 1 {
            SmartFocusMultiStageView(
                controller: controller,
                size: size,
                isLandscape: isLandscape,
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
                            isTrigger: ch.isTrigger,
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
                ProgressView().tint(.white)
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
                    Button {
                        showFullscreen = true
                    } label: {
                        Image(systemName: "arrow.up.left.and.arrow.down.right")
                            .font(.system(size: 12, weight: .semibold))
                            .foregroundStyle(.white)
                            .padding(6)
                            .background(Color.black.opacity(0.62))
                            .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                    }
                    .accessibilityLabel("全屏播放")
                }
                .padding(.horizontal, 10)
                .padding(.top, 10)

                TeslaVideoHUDView(telemetry: controller.currentTelemetry)
            }
        }
    }

    private func configureController(for segment: EventSegment? = nil) {
        let seg = segment ?? activeSegment
        let aligned = seg?.clipsByCamera ?? event.alignedClipsByCamera()
        let channels = event.orderedCameras.map { cam -> PlaybackChannel in
            let clip = aligned[cam.id] ?? event.clip(for: cam.id)
            return PlaybackChannel(
                id: cam.id,
                label: cam.label,
                streamURL: clip.flatMap { store.client?.streamURL(forClipId: $0.id) },
                previewStreamURL: clip.flatMap { store.client?.streamURL(forClipId: $0.id, quality: "preview") },
                clipId: clip?.id,
                recordedAt: clip?.startAt ?? seg?.startAt ?? event.startAt,
                isTrigger: event.eventType == .sentry && cam.id == event.triggerCamera
            )
        }
        let fallback = activeClip?.telemetry ?? event.telemetry
        let evAt = event.effectiveEventAt
        // If this segment contains the sentry trigger, start 5s before the red marker (Tesla Dashcam style)!
        var initialPos: Double? = nil
        if let seg, seg.containsTrigger, let evAt {
            let rawOff = evAt.timeIntervalSince(seg.startAt)
            if rawOff > 5 {
                initialPos = max(0, rawOff - 5)
            }
        }
        controller.configure(
            channels: channels,
            client: store.client,
            fallbackTelemetry: fallback,
            loop: false,
            preservePosition: false,
            autoPlay: true,
            eventAt: evAt,
            initialPositionSec: initialPos,
            streamQuality: store.multiStreamQuality
        )
    }
}
