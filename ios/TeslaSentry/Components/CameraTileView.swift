import AVFoundation
import SwiftUI
import UIKit

/// Pure AVPlayerLayer wrapper (no AVPlayerViewController / no _UIPhysicalButtonInteraction).
/// Safe for 4-way / 6-way simultaneous camera grids inside TabView, ScrollView, and fullscreen sheets.
struct AVPlayerLayerRepresentable: UIViewRepresentable {
    let player: AVPlayer?
    var videoGravity: AVLayerVideoGravity = .resizeAspectFill

    func makeUIView(context: Context) -> PlayerContainerView {
        let view = PlayerContainerView()
        view.playerLayer.videoGravity = videoGravity
        view.playerLayer.player = player
        return view
    }

    func updateUIView(_ uiView: PlayerContainerView, context: Context) {
        if uiView.playerLayer.player !== player {
            uiView.playerLayer.player = player
        }
        if uiView.playerLayer.videoGravity != videoGravity {
            uiView.playerLayer.videoGravity = videoGravity
        }
    }

    static func dismantleUIView(_ uiView: PlayerContainerView, coordinator: ()) {
        uiView.playerLayer.player = nil
    }
}

final class PlayerContainerView: UIView {
    override static var layerClass: AnyClass { AVPlayerLayer.self }

    var playerLayer: AVPlayerLayer {
        layer as! AVPlayerLayer
    }

    override init(frame: CGRect) {
        super.init(frame: frame)
        backgroundColor = .clear
        isUserInteractionEnabled = false
    }

    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }
}

enum VideoTimestampFormat {
    private static let compactFmt: DateFormatter = {
        let df = DateFormatter()
        df.dateFormat = "HH:mm:ss"
        return df
    }()

    private static let mediumFmt: DateFormatter = {
        let df = DateFormatter()
        df.dateFormat = "MM-dd HH:mm:ss"
        return df
    }()

    private static let fullFmt: DateFormatter = {
        let df = DateFormatter()
        df.dateFormat = "yyyy-MM-dd HH:mm:ss"
        return df
    }()

    static func string(base: Date?, offsetSec: Double, compact: Bool = false, full: Bool = false) -> String? {
        guard let base else { return nil }
        let safeOffset = offsetSec.isFinite && offsetSec >= 0 ? offsetSec : 0
        let current = base.addingTimeInterval(safeOffset)
        if full {
            return fullFmt.string(from: current)
        }
        return compact ? compactFmt.string(from: current) : mediumFmt.string(from: current)
    }
}

struct CameraTileView: View {
    let label: String
    let streamURL: URL?
    let badgeText: String?
    let showLiveDot: Bool
    var recordedAt: Date? = nil
    var compactTimestamp: Bool = true
    var isActive: Bool = true
    var videoGravity: AVLayerVideoGravity = .resizeAspectFill
    var aspectRatio: CGFloat? = 16.0 / 10.0
    var cornerRadius: CGFloat = 12

    @State private var player: AVPlayer?
    @State private var loadedURL: URL?
    @State private var endObserver: NSObjectProtocol?
    @State private var timeObserver: Any?
    @State private var playbackSeconds: Double = 0

    private var formattedTimestamp: String? {
        VideoTimestampFormat.string(base: recordedAt, offsetSec: playbackSeconds, compact: compactTimestamp)
    }

    var body: some View {
        let tile = ZStack {
            Color(red: 0.12, green: 0.13, blue: 0.15)

            if let player {
                AVPlayerLayerRepresentable(player: player, videoGravity: videoGravity)
            } else {
                VStack(spacing: 6) {
                    Image(systemName: "video.fill")
                        .font(.system(size: 18))
                        .foregroundStyle(.white.opacity(0.32))
                }
            }

            VStack {
                HStack(alignment: .top, spacing: 6) {
                    if let ts = formattedTimestamp {
                        Text(ts)
                            .font(.system(size: compactTimestamp ? 10 : 11, weight: .medium, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(.white)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2.5)
                            .background(Color.black.opacity(0.60))
                            .clipShape(RoundedRectangle(cornerRadius: 5, style: .continuous))
                    }
                    Spacer(minLength: 4)
                    if let badgeText, !badgeText.isEmpty {
                        HStack(spacing: 4) {
                            if showLiveDot {
                                Circle()
                                    .fill(Color.red)
                                    .frame(width: 5, height: 5)
                            }
                            Text(badgeText)
                                .font(.system(size: 9.5, weight: .semibold))
                                .foregroundStyle(.white)
                        }
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2.5)
                        .background(Color.black.opacity(0.55))
                        .clipShape(RoundedRectangle(cornerRadius: 5, style: .continuous))
                    }
                }
                Spacer()
                HStack {
                    Text(label)
                        .font(.system(size: 11, weight: .medium))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 2.5)
                        .background(Color.black.opacity(0.58))
                        .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                    Spacer()
                }
            }
            .padding(7)
        }

        Group {
            if let ratio = aspectRatio {
                tile.aspectRatio(ratio, contentMode: .fit)
            } else {
                tile
            }
        }
        .clipShape(RoundedRectangle(cornerRadius: cornerRadius, style: .continuous))
        .onAppear { syncActivity() }
        .onChange(of: isActive) { _, _ in syncActivity() }
        .onChange(of: streamURL) { _, _ in syncActivity() }
        .onDisappear { teardownPlayer() }
    }

    private func syncActivity() {
        if isActive {
            attachAndPlay()
        } else {
            teardownPlayer()
        }
    }

    private func attachAndPlay() {
        guard isActive, let url = streamURL else {
            teardownPlayer()
            return
        }
        if loadedURL == url, let existing = player {
            existing.play()
            return
        }
        teardownPlayer()
        playbackSeconds = 0
        let item = AVPlayerItem(asset: AVURLAsset(url: url))
        item.preferredForwardBufferDuration = 2.5
        let p = AVPlayer(playerItem: item)
        p.isMuted = true
        p.actionAtItemEnd = .none
        p.automaticallyWaitsToMinimizeStalling = true
        endObserver = NotificationCenter.default.addObserver(
            forName: .AVPlayerItemDidPlayToEndTime,
            object: item,
            queue: .main
        ) { _ in
            p.seek(to: .zero)
            p.play()
        }
        let interval = CMTime(seconds: 0.5, preferredTimescale: 600)
        timeObserver = p.addPeriodicTimeObserver(forInterval: interval, queue: .main) { time in
            let secs = CMTimeGetSeconds(time)
            if secs.isFinite && secs >= 0 {
                playbackSeconds = secs
            }
        }
        p.play()
        loadedURL = url
        player = p
    }

    private func teardownPlayer() {
        if let obs = timeObserver, let p = player {
            p.removeTimeObserver(obs)
            timeObserver = nil
        }
        if let obs = endObserver {
            NotificationCenter.default.removeObserver(obs)
            endObserver = nil
        }
        player?.pause()
        player?.replaceCurrentItem(with: nil)
        player = nil
        loadedURL = nil
        playbackSeconds = 0
    }
}

/// Synchronized tile backed by an externally managed AVPlayer from MultiCameraPlaybackController.
/// Guarantees frame-locked timestamps and zero duplicate player allocations across multi-view and fullscreen.
struct SyncedCameraTileView: View {
    let label: String
    let player: AVPlayer?
    let timestampText: String?
    var badgeText: String? = nil
    var showLiveDot: Bool = false
    var isTrigger: Bool = false
    var playbackState: ChannelPlaybackState = .playing
    var onRetry: (() -> Void)? = nil
    var videoGravity: AVLayerVideoGravity = .resizeAspectFill
    var cornerRadius: CGFloat = 4

    var body: some View {
        ZStack {
            Color(red: 0.08, green: 0.09, blue: 0.11)

            if let player {
                AVPlayerLayerRepresentable(player: player, videoGravity: videoGravity)
            } else {
                Image(systemName: "video.fill")
                    .font(.system(size: 18))
                    .foregroundStyle(.white.opacity(0.28))
            }

            if case .failed(let msg) = playbackState {
                VStack(spacing: 6) {
                    Image(systemName: "arrow.clockwise.circle.fill")
                        .font(.system(size: 22))
                        .foregroundStyle(.white.opacity(0.9))
                    Text("\(msg) · 点击重试")
                        .font(.system(size: 10.5, weight: .medium))
                        .foregroundStyle(.white.opacity(0.9))
                        .lineLimit(1)
                }
                .padding(.horizontal, 10)
                .padding(.vertical, 6)
                .background(Color.black.opacity(0.72))
                .clipShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
                .onTapGesture {
                    onRetry?()
                }
            }

            VStack {
                HStack(alignment: .top, spacing: 4) {
                    if let ts = timestampText, !ts.isEmpty {
                        Text(ts)
                            .font(.system(size: 10, weight: .medium, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(.white)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(Color.black.opacity(0.62))
                            .clipShape(RoundedRectangle(cornerRadius: 4, style: .continuous))
                    }
                    Spacer(minLength: 4)
                    if let badgeText, !badgeText.isEmpty {
                        HStack(spacing: 4) {
                            if showLiveDot {
                                Circle().fill(Color.red).frame(width: 5, height: 5)
                            }
                            Text(badgeText)
                                .font(.system(size: 9.5, weight: .semibold))
                                .foregroundStyle(.white)
                        }
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.black.opacity(0.58))
                        .clipShape(RoundedRectangle(cornerRadius: 4, style: .continuous))
                    }
                }
                Spacer()
                HStack {
                    HStack(spacing: 4) {
                        if isTrigger {
                            Circle().fill(Color.red).frame(width: 6, height: 6)
                        }
                        Text(label)
                            .font(.system(size: 11, weight: .medium))
                            .foregroundStyle(.white)
                    }
                    .padding(.horizontal, 7)
                    .padding(.vertical, 2.5)
                    .background(Color.black.opacity(0.62))
                    .clipShape(RoundedRectangle(cornerRadius: 5, style: .continuous))
                    Spacer()
                    switch playbackState {
                    case .connecting(let sec):
                        HStack(spacing: 4) {
                            ProgressView()
                                .controlSize(.mini)
                                .tint(.white.opacity(0.9))
                            Text(sec >= 2 ? "连接中 \(sec)s" : "连接中")
                                .font(.system(size: 9.5, weight: .semibold, design: .monospaced))
                                .monospacedDigit()
                                .foregroundStyle(.white.opacity(0.92))
                        }
                        .padding(.horizontal, 6)
                        .padding(.vertical, 3)
                        .background(Color.black.opacity(0.66))
                        .clipShape(Capsule())
                    case .buffering(let pct):
                        HStack(spacing: 4) {
                            ProgressView()
                                .controlSize(.mini)
                                .tint(.white.opacity(0.9))
                            Text("缓冲 \(pct)%")
                                .font(.system(size: 9.5, weight: .semibold, design: .monospaced))
                                .monospacedDigit()
                                .foregroundStyle(.white.opacity(0.92))
                        }
                        .padding(.horizontal, 6)
                        .padding(.vertical, 3)
                        .background(Color.black.opacity(0.66))
                        .clipShape(Capsule())
                    case .ready:
                        HStack(spacing: 3) {
                            Image(systemName: "checkmark.circle.fill")
                                .font(.system(size: 10))
                                .foregroundStyle(.green)
                            Text("就绪")
                                .font(.system(size: 9.5, weight: .semibold))
                                .foregroundStyle(.white.opacity(0.92))
                        }
                        .padding(.horizontal, 6)
                        .padding(.vertical, 3)
                        .background(Color.black.opacity(0.66))
                        .clipShape(Capsule())
                    case .idle, .playing, .failed:
                        EmptyView()
                    }
                }
            }
            .padding(6)
        }
        .clipped()
        .clipShape(RoundedRectangle(cornerRadius: cornerRadius, style: .continuous))
    }
}

/// Lightweight floating progress pill shown when multi-camera sync barrier or single stream is buffering.
/// Uses solid translucent fill (no live blur over 6 video surfaces) to guarantee 60fps UI responsiveness.
struct SyncBufferingBannerView: View {
    @ObservedObject var controller: MultiCameraPlaybackController

    var body: some View {
        if controller.isBarrierBuffering, let label = controller.bufferingLabel {
            VStack(spacing: 6) {
                HStack(spacing: 8) {
                    ProgressView()
                        .controlSize(.small)
                        .tint(.white)
                    Text(label)
                        .font(.system(size: 12, weight: .semibold))
                        .monospacedDigit()
                        .foregroundStyle(.white)
                        .lineLimit(1)
                    if controller.isMultiMode {
                        HStack(spacing: 6) {
                            if controller.streamQuality == .full {
                                Button("切智能") {
                                    controller.setStreamQuality(.smart)
                                }
                                .font(.system(size: 11, weight: .semibold))
                                .foregroundStyle(.white)
                                .padding(.horizontal, 8)
                                .padding(.vertical, 3)
                                .background(Color.green.opacity(0.85))
                                .clipShape(Capsule())
                            }
                            if controller.streamQuality != .preview {
                                Button("省流") {
                                    controller.setStreamQuality(.preview)
                                }
                                .font(.system(size: 11, weight: .semibold))
                                .foregroundStyle(.white)
                                .padding(.horizontal, 8)
                                .padding(.vertical, 3)
                                .background(Color.white.opacity(0.22))
                                .clipShape(Capsule())
                            }
                            Button("切单路") {
                                controller.setMultiMode(false)
                            }
                            .font(.system(size: 11, weight: .semibold))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 8)
                            .padding(.vertical, 3)
                            .background(Color.blue)
                            .clipShape(Capsule())
                        }
                    }
                }
                HStack(spacing: 8) {
                    ProgressView(value: controller.overallLoadProgress, total: 1.0)
                        .tint(.blue)
                        .frame(maxWidth: 150)
                    NetworkStatsPillView(
                        speedText: controller.downloadSpeedText ?? "0 KB/s",
                        speedBytesPerSec: controller.downloadBytesPerSec,
                        latencyMs: controller.latencyMs,
                        latencyLabelOverride: controller.latencyText,
                        darkStyle: true,
                        showBackground: false
                    )
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 9)
            .background(Color.black.opacity(0.80))
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: 12, style: .continuous)
                    .stroke(Color.white.opacity(0.16), lineWidth: 1)
            )
        }
    }
}

/// Compact real-time network speed and gateway RTT latency readout (no middle-dot separator).
struct NetworkStatsPillView: View {
    let speedText: String
    let speedBytesPerSec: Double
    let latencyMs: Int?
    var latencyLabelOverride: String? = nil
    var darkStyle: Bool = false
    var showBackground: Bool = true

    private var speedColor: Color {
        if speedBytesPerSec < 1024 {
            return darkStyle ? Color.white.opacity(0.72) : Color.secondary
        }
        return darkStyle ? Color.green : Color.blue
    }

    private var resolvedLatencyText: String {
        if let ms = latencyMs {
            return "\(ms)ms"
        }
        if let ov = latencyLabelOverride, !ov.isEmpty {
            return ov
        }
        return "--ms"
    }

    private var latencyColor: Color {
        guard let ms = latencyMs else {
            if latencyLabelOverride == "超时" {
                return .red
            }
            return darkStyle ? Color.white.opacity(0.62) : Color.secondary
        }
        if ms < 80 { return .green }
        if ms < 200 { return .orange }
        return .red
    }

    var body: some View {
        let content = HStack(spacing: 6) {
            Text("↓\(speedText)")
                .foregroundStyle(speedColor)
            Text(resolvedLatencyText)
                .foregroundStyle(latencyColor)
        }
        .font(.system(size: 10.5, weight: .semibold, design: .monospaced))
        .monospacedDigit()
        .lineLimit(1)
        .fixedSize(horizontal: true, vertical: false)

        if showBackground {
            content
                .padding(.horizontal, 7)
                .padding(.vertical, 3)
                .background(darkStyle ? Color.black.opacity(0.55) : Color(.tertiarySystemFill))
                .clipShape(Capsule())
        } else {
            content
        }
    }
}

/// Compact pill menu allowing instant switching between Smart Focus (1x 36fps + aux 2fps),
/// Full HD (all 36fps for LAN), and Preview (all 2fps for weak cellular).
struct MultiStreamQualityMenu: View {
    @Binding var quality: MultiStreamQuality
    var darkStyle: Bool = false

    private var iconName: String {
        switch quality {
        case .smart: return "sparkles.rectangle.stack"
        case .full: return "sparkles.tv"
        case .preview: return "bolt.fill"
        }
    }

    private var lightForeground: Color {
        switch quality {
        case .smart: return .blue
        case .full: return .indigo
        case .preview: return .secondary
        }
    }

    var body: some View {
        Menu {
            ForEach(MultiStreamQuality.allCases) { option in
                Button {
                    quality = option
                } label: {
                    HStack {
                        Text(option.menuLabel)
                        if quality == option {
                            Image(systemName: "checkmark")
                        }
                    }
                }
            }
        } label: {
            HStack(spacing: 4) {
                Image(systemName: iconName)
                    .font(.system(size: 11, weight: .semibold))
                Text(quality.shortLabel)
                    .font(.caption.weight(.semibold))
            }
            .foregroundStyle(darkStyle ? .white : lightForeground)
            .padding(.horizontal, 10)
            .padding(.vertical, 5.5)
            .background(darkStyle ? Color.black.opacity(0.62) : Color(.tertiarySystemFill))
            .clipShape(Capsule())
        }
    }
}

/// Smart Focus multi-camera stage: 1 large 36fps hero viewport + compact 2fps auxiliary thumbnails.
/// Tapping any auxiliary thumbnail promotes it to the 36fps hero viewport seamlessly at currentTime.
struct SmartFocusMultiStageView: View {
    @ObservedObject var controller: MultiCameraPlaybackController
    let size: CGSize
    let isLandscape: Bool
    var badgeText: String? = nil
    var showLiveDot: Bool = false
    var showTelemetryHUD: Bool = true
    var showTopTimestamp: Bool = true

    var body: some View {
        let aux = controller.secondaryChannels
        let spacing: CGFloat = 3

        if aux.isEmpty {
            heroView
                .frame(width: size.width, height: size.height)
        } else if isLandscape {
            let auxCols = aux.count > 3 ? 2 : 1
            let auxRows = max(1, Int(ceil(Double(aux.count) / Double(auxCols))))
            let auxRatio: CGFloat = auxCols == 2 ? 0.34 : 0.24
            let auxTotalW = max(auxCols == 2 ? 190 : 118, size.width * auxRatio)
            let heroW = max(160, size.width - auxTotalW - spacing)
            let tileW = max(64, (auxTotalW - CGFloat(auxCols - 1) * spacing) / CGFloat(auxCols))
            let tileH = max(52, (size.height - CGFloat(auxRows - 1) * spacing) / CGFloat(auxRows))
            let cols = Array(repeating: GridItem(.flexible(), spacing: spacing), count: auxCols)

            HStack(spacing: spacing) {
                heroView
                    .frame(width: heroW, height: size.height)
                auxGrid(aux: aux, cols: cols, spacing: spacing, tileW: tileW, tileH: tileH)
                    .frame(width: auxTotalW, height: size.height)
            }
            .frame(width: size.width, height: size.height)
        } else {
            let auxCols = min(3, max(1, aux.count))
            let auxRows = max(1, Int(ceil(Double(aux.count) / Double(auxCols))))
            let auxRatio: CGFloat = auxRows == 1 ? 0.25 : 0.36
            let auxTotalH = max(auxRows == 1 ? 82 : 138, size.height * auxRatio)
            let heroH = max(140, size.height - auxTotalH - spacing)
            let tileW = max(68, (size.width - CGFloat(auxCols - 1) * spacing) / CGFloat(auxCols))
            let tileH = max(52, (auxTotalH - CGFloat(auxRows - 1) * spacing) / CGFloat(auxRows))
            let cols = Array(repeating: GridItem(.flexible(), spacing: spacing), count: auxCols)

            VStack(spacing: spacing) {
                heroView
                    .frame(width: size.width, height: heroH)
                auxGrid(aux: aux, cols: cols, spacing: spacing, tileW: tileW, tileH: tileH)
                    .frame(width: size.width, height: auxTotalH)
            }
            .frame(width: size.width, height: size.height)
        }
    }

    private var heroView: some View {
        ZStack {
            Color(red: 0.06, green: 0.07, blue: 0.09)

            if let ch = controller.activeChannel {
                if let p = controller.player(for: ch.id) {
                    AVPlayerLayerRepresentable(player: p, videoGravity: .resizeAspect)
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                } else {
                    ProgressView().tint(.white)
                }

                if case .failed(let msg) = controller.state(for: ch.id) {
                    Button {
                        controller.retryChannel(ch.id)
                    } label: {
                        Label("\(msg) · 点击重试", systemImage: "arrow.clockwise")
                            .font(.footnote.weight(.medium))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 8)
                            .background(Color.black.opacity(0.75))
                            .clipShape(Capsule())
                    }
                }

                VStack(spacing: 6) {
                    if showTopTimestamp {
                        HStack(alignment: .top, spacing: 6) {
                            if let ts = controller.formattedWallTime(compact: false, full: true) {
                                Text(ts)
                                    .font(.system(size: 11, weight: .medium, design: .monospaced))
                                    .monospacedDigit()
                                    .foregroundStyle(.white)
                                    .padding(.horizontal, 8)
                                    .padding(.vertical, 3)
                                    .background(Color.black.opacity(0.62))
                                    .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                            }
                            Spacer(minLength: 4)
                            if let badgeText, !badgeText.isEmpty {
                                HStack(spacing: 4) {
                                    if showLiveDot {
                                        Circle().fill(Color.red).frame(width: 5, height: 5)
                                    }
                                    Text(badgeText)
                                        .font(.system(size: 10, weight: .semibold))
                                        .foregroundStyle(.white)
                                }
                                .padding(.horizontal, 7)
                                .padding(.vertical, 3)
                                .background(Color.black.opacity(0.62))
                                .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                            }
                        }
                    }

                    if showTelemetryHUD {
                        TeslaVideoHUDView(telemetry: controller.currentTelemetry)
                    }

                    Spacer()

                    HStack {
                        HStack(spacing: 5) {
                            if ch.isTrigger {
                                Circle().fill(Color.red).frame(width: 6, height: 6)
                            }
                            Text(ch.label)
                                .font(.system(size: 11.5, weight: .semibold))
                                .foregroundStyle(.white)
                            Text("原画")
                                .font(.system(size: 9.5, weight: .semibold))
                                .foregroundStyle(.white.opacity(0.9))
                                .padding(.horizontal, 5)
                                .padding(.vertical, 1.5)
                                .background(Color.blue.opacity(0.85))
                                .clipShape(Capsule())
                        }
                        .padding(.horizontal, 8)
                        .padding(.vertical, 4)
                        .background(Color.black.opacity(0.65))
                        .clipShape(RoundedRectangle(cornerRadius: 7, style: .continuous))
                        Spacer()
                    }
                }
                .padding(8)
                .allowsHitTesting(false)
            } else {
                ProgressView().tint(.white)
            }
        }
        .clipped()
    }

    private func auxGrid(
        aux: [PlaybackChannel],
        cols: [GridItem],
        spacing: CGFloat,
        tileW: CGFloat,
        tileH: CGFloat
    ) -> some View {
        LazyVGrid(columns: cols, spacing: spacing) {
            ForEach(aux) { ch in
                Button {
                    controller.selectCamera(ch.id)
                } label: {
                    SyncedCameraTileView(
                        label: ch.label,
                        player: controller.player(for: ch.id),
                        timestampText: nil,
                        isTrigger: ch.isTrigger,
                        playbackState: controller.state(for: ch.id),
                        onRetry: { controller.retryChannel(ch.id) },
                        videoGravity: .resizeAspectFill,
                        cornerRadius: 4
                    )
                    .frame(width: tileW, height: tileH)
                }
                .buttonStyle(.plain)
            }
        }
    }
}
