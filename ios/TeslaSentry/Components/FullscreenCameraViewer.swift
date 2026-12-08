import AVFoundation
import SwiftUI
import UIKit

/// True full-bleed fullscreen player sharing the live MultiCameraPlaybackController:
/// supports instant Single/Multi-camera switching, landscape/portrait rotation,
/// live ticking frame timestamp, live-updating SEI telemetry HUD, and standalone timeline + speed controls.
struct FullscreenCameraViewer: View {
    @Environment(\.dismiss) private var dismiss

    let title: String
    let badgeText: String?
    let showLiveDot: Bool
    @ObservedObject var controller: MultiCameraPlaybackController
    var showTimelineControls: Bool = true

    @State private var showControls: Bool = true

    var body: some View {
        GeometryReader { geo in
            let isLandscape = geo.size.width > geo.size.height

            ZStack {
                Color.black.ignoresSafeArea()

                if controller.isMultiMode {
                    if controller.streamQuality == .smart && controller.channels.count > 1 {
                        SmartFocusMultiStageView(
                            controller: controller,
                            size: geo.size,
                            isLandscape: isLandscape,
                            badgeText: badgeText,
                            showLiveDot: showLiveDot,
                            showTelemetryHUD: false,
                            showTopTimestamp: false
                        )
                    } else {
                        fullscreenMultiGrid(size: geo.size, isLandscape: isLandscape)
                    }
                } else {
                    fullscreenSingleStage
                }

                SyncBufferingBannerView(controller: controller)

                // Persistent subtle timestamp + HUD when controls are hidden
                if !showControls {
                    VStack(spacing: 8) {
                        HStack(spacing: 8) {
                            if !controller.isMultiMode, let ch = controller.activeChannel {
                                Text(ch.label)
                                    .font(.caption.weight(.semibold))
                            }
                            if let ts = controller.formattedWallTime(compact: false, full: true) {
                                Text(ts)
                                    .font(.system(size: 12, weight: .medium, design: .monospaced))
                                    .monospacedDigit()
                            }
                        }
                        .foregroundStyle(.white)
                        .padding(.horizontal, 10)
                        .padding(.vertical, 5)
                        .background(Color.black.opacity(0.58))
                        .clipShape(Capsule())

                        TeslaVideoHUDView(telemetry: controller.currentTelemetry)
                        Spacer()
                    }
                    .padding(.top, 14)
                    .allowsHitTesting(false)
                }

                // Interactive HUD Overlay
                if showControls {
                    VStack(spacing: 0) {
                        topBar(isLandscape: isLandscape)

                        if let tel = controller.currentTelemetry, tel.hasData {
                            TeslaVideoHUDView(telemetry: tel)
                                .padding(.top, 4)
                        }

                        Spacer()

                        bottomBar
                    }
                    .transition(.opacity)
                }
            }
            .contentShape(Rectangle())
            .onTapGesture {
                withAnimation(.easeInOut(duration: 0.2)) {
                    showControls.toggle()
                }
            }
        }
        .statusBarHidden(true)
        .persistentSystemOverlays(.hidden)
        .onDisappear {
            requestOrientation(.portrait)
        }
    }

    @ViewBuilder
    private func fullscreenMultiGrid(size: CGSize, isLandscape: Bool) -> some View {
        let count = max(1, controller.channels.count)
        let colCount = isLandscape ? (count > 4 ? 3 : 2) : 2
        let rowCount = Int(ceil(Double(count) / Double(colCount)))
        let spacing: CGFloat = 2
        let tileW = max(80, (size.width - CGFloat(colCount - 1) * spacing) / CGFloat(colCount))
        let tileH = max(80, (size.height - CGFloat(rowCount - 1) * spacing) / CGFloat(rowCount))
        let cols = Array(repeating: GridItem(.flexible(), spacing: spacing), count: colCount)
        let tileTS = controller.formattedWallTime(compact: !isLandscape, full: false)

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
                        showLiveDot: showLiveDot,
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

    private var fullscreenSingleStage: some View {
        ZStack {
            if let ch = controller.activeChannel, let p = controller.player(for: ch.id) {
                AVPlayerLayerRepresentable(player: p, videoGravity: .resizeAspect)
                    .ignoresSafeArea()
            } else {
                VStack(spacing: 10) {
                    Image(systemName: "video.slash")
                        .font(.system(size: 32))
                        .foregroundStyle(.white.opacity(0.45))
                    Text("当前摄像头暂无画面")
                        .font(.subheadline)
                        .foregroundStyle(.white.opacity(0.6))
                }
            }
        }
    }

    private func topBar(isLandscape: Bool) -> some View {
        HStack(spacing: 10) {
            Button {
                dismiss()
            } label: {
                Image(systemName: "xmark")
                    .font(.system(size: 15, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 34, height: 34)
                    .background(Color.black.opacity(0.62))
                    .clipShape(Circle())
            }

            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Text(controller.isMultiMode ? title : "\(title) · \(controller.activeChannel?.label ?? "")")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(.white)
                        .lineLimit(1)
                    if let badgeText, !badgeText.isEmpty {
                        HStack(spacing: 4) {
                            if showLiveDot {
                                Circle().fill(Color.red).frame(width: 5, height: 5)
                            }
                            Text(badgeText)
                                .font(.system(size: 10, weight: .semibold))
                        }
                        .foregroundStyle(.white)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.white.opacity(0.18))
                        .clipShape(Capsule())
                    }
                }
                HStack(spacing: 8) {
                    if let ts = controller.formattedWallTime(compact: false, full: true) {
                        Text(ts)
                            .font(.system(size: 12, weight: .medium, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(.white.opacity(0.88))
                    }
                    if let speed = controller.downloadSpeedText {
                        Text("↓ \(speed)")
                            .font(.system(size: 11, weight: .semibold, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(controller.downloadBytesPerSec < 1024 ? .white.opacity(0.65) : .green)
                            .lineLimit(1)
                    }
                }
            }

            Spacer(minLength: 6)

            if controller.isMultiMode {
                MultiStreamQualityMenu(
                    quality: Binding(
                        get: { controller.streamQuality },
                        set: { controller.setStreamQuality($0) }
                    ),
                    darkStyle: true
                )
            }

            // Single / Multi-camera switcher inside fullscreen
            HStack(spacing: 2) {
                modePill(title: "多路", active: controller.isMultiMode) {
                    controller.setMultiMode(true)
                }
                modePill(title: "单路", active: !controller.isMultiMode) {
                    controller.setMultiMode(false)
                }
            }
            .padding(2)
            .background(Color.black.opacity(0.62))
            .clipShape(Capsule())

            // Rotate orientation button (works even with system orientation lock)
            Button {
                requestOrientation(isLandscape ? .portrait : .landscapeRight)
            } label: {
                Image(systemName: isLandscape ? "rectangle.portrait.rotate" : "rectangle.landscape.rotate")
                    .font(.system(size: 14, weight: .medium))
                    .foregroundStyle(.white)
                    .frame(width: 34, height: 34)
                    .background(Color.black.opacity(0.62))
                    .clipShape(Circle())
            }
            .accessibilityLabel(isLandscape ? "切换竖屏" : "切换横屏")
        }
        .padding(.horizontal, 16)
        .padding(.top, 12)
        .padding(.bottom, 10)
        .background(
            LinearGradient(
                colors: [Color.black.opacity(0.78), Color.black.opacity(0.0)],
                startPoint: .top,
                endPoint: .bottom
            )
        )
    }

    private func modePill(title: String, active: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Text(title)
                .font(.caption.weight(.semibold))
                .foregroundStyle(active ? .black : .white)
                .padding(.horizontal, 11)
                .padding(.vertical, 6)
                .background(active ? Color.white : Color.clear)
                .clipShape(Capsule())
        }
        .buttonStyle(.plain)
    }

    private var bottomBar: some View {
        VStack(spacing: 8) {
            if !controller.isMultiMode {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 8) {
                        ForEach(controller.channels) { ch in
                            let selected = ch.id == controller.activeChannel?.id
                            Button {
                                controller.selectCamera(ch.id)
                            } label: {
                                HStack(spacing: 5) {
                                    if ch.isTrigger {
                                        Circle()
                                            .fill(selected ? Color.red : Color.red)
                                            .frame(width: 6, height: 6)
                                    }
                                    Text(ch.label)
                                        .font(.caption.weight(.semibold))
                                }
                                .foregroundStyle(selected ? .black : .white)
                                .padding(.horizontal, 12)
                                .padding(.vertical, 6)
                                .background(selected ? Color.white : Color.white.opacity(0.18))
                                .clipShape(Capsule())
                            }
                            .buttonStyle(.plain)
                        }
                    }
                    .padding(.horizontal, 4)
                }
            }

            if showTimelineControls {
                PlaybackControlBar(controller: controller, darkStyle: true)
            }
        }
        .padding(.horizontal, 14)
        .padding(.bottom, 14)
        .padding(.top, 10)
        .opacity((!controller.isMultiMode || showTimelineControls) ? 1 : 0)
        .background(
            LinearGradient(
                colors: [Color.black.opacity(0.0), Color.black.opacity(0.84)],
                startPoint: .top,
                endPoint: .bottom
            )
        )
    }

    private func requestOrientation(_ mask: UIInterfaceOrientationMask) {
        guard let scene = UIApplication.shared.connectedScenes.first as? UIWindowScene else { return }
        scene.requestGeometryUpdate(.iOS(interfaceOrientations: mask)) { _ in }
    }
}
