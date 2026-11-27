import SwiftUI

struct LiveView: View {
    @EnvironmentObject private var store: GatewayStore
    @Environment(\.horizontalSizeClass) private var horizontalSizeClass

    @State private var isMultiMode: Bool = true
    @State private var selectedCameraId: String = "front"

    private var cameras: [CameraInfo] {
        store.availableCameras
    }

    private var statusLabel: String {
        if !store.isOnline { return "设备离线" }
        guard let caps = store.liveCapabilities else { return "正在连接" }
        switch caps.mode {
        case .webrtc:
            return "实时预览"
        case .rollingClip:
            return "近实时回放，延迟约 \(max(10, caps.estimatedLagSec)) 秒"
        case .unsupported:
            return caps.reason ?? "当前固件不支持实时视频"
        }
    }

    private var badgeText: String? {
        guard store.isOnline, let caps = store.liveCapabilities, caps.supported else { return nil }
        return caps.mode == .webrtc ? "LIVE" : "约 \(max(10, caps.estimatedLagSec))s"
    }

    private var statusColor: Color {
        if !store.isOnline { return .red }
        switch store.liveCapabilities?.mode {
        case .webrtc: return .green
        case .rollingClip: return .orange
        default: return .red
        }
    }

    private var gridColumnCount: Int {
        // Portrait: fixed 2 columns (2x2 for 4 cams, 2x3 for 6 cams)
        // Landscape / wide: 3 columns for 6 cams (3x2)
        if horizontalSizeClass == .regular && cameras.count > 4 {
            return 3
        }
        return 2
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    // Header + Multi / Single segmented control
                    HStack(alignment: .center) {
                        HStack(spacing: 6) {
                            Circle()
                                .fill(statusColor)
                                .frame(width: 8, height: 8)
                            Text(statusLabel)
                                .font(.subheadline)
                                .foregroundStyle(.secondary)
                        }
                        Spacer()
                        Picker("布局", selection: $isMultiMode) {
                            Text("多路").tag(true)
                            Text("单路").tag(false)
                        }
                        .pickerStyle(.segmented)
                        .frame(width: 112)
                    }

                    if isMultiMode {
                        let cols = Array(repeating: GridItem(.flexible(), spacing: 4), count: gridColumnCount)
                        LazyVGrid(columns: cols, spacing: 4) {
                            ForEach(cameras) { cam in
                                let track = store.liveSession?.tracks.first(where: { $0.cameraId == cam.id })
                                let url = track.flatMap { store.client?.resolveTrackURL($0) }
                                Button {
                                    selectedCameraId = cam.id
                                    isMultiMode = false
                                } label: {
                                    CameraTileView(
                                        label: cam.label,
                                        streamURL: url,
                                        badgeText: badgeText,
                                        showLiveDot: store.liveCapabilities?.mode == .webrtc
                                    )
                                }
                                .buttonStyle(.plain)
                            }
                        }

                        HStack {
                            Text("\(cameras.count) 路同步预览 · 点击画面放大")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                            Spacer()
                            Text("高清")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                    } else {
                        let activeCam = cameras.first(where: { $0.id == selectedCameraId }) ?? cameras.first
                        let track = store.liveSession?.tracks.first(where: { $0.cameraId == activeCam?.id })
                        let url = track.flatMap { store.client?.resolveTrackURL($0) }

                        ZStack(alignment: .bottomTrailing) {
                            CameraTileView(
                                label: activeCam?.label ?? "前视",
                                streamURL: url,
                                badgeText: badgeText,
                                showLiveDot: store.liveCapabilities?.mode == .webrtc
                            )

                            Button("多路同看") {
                                isMultiMode = true
                            }
                            .font(.caption.weight(.medium))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 10)
                            .padding(.vertical, 5)
                            .background(Color.black.opacity(0.6))
                            .clipShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
                            .padding(10)
                        }

                        // Horizontal scrollable camera switcher (adapts to 4 / 6 / N cameras)
                        ScrollView(.horizontal, showsIndicators: false) {
                            HStack(spacing: 8) {
                                ForEach(cameras) { cam in
                                    let active = cam.id == (activeCam?.id ?? "")
                                    Button {
                                        selectedCameraId = cam.id
                                    } label: {
                                        Text(cam.label)
                                            .font(.subheadline.weight(.medium))
                                            .foregroundStyle(active ? .white : .primary)
                                            .padding(.horizontal, 13)
                                            .padding(.vertical, 8)
                                            .background(active ? Color.blue : Color(.systemBackground))
                                            .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                        }
                    }

                    // Conditional Tesla instrument cluster (hidden if no telemetry)
                    if let tel = store.latestTelemetry, tel.hasData {
                        VStack(alignment: .leading, spacing: 6) {
                            Text("视频遥测")
                                .font(.footnote.weight(.medium))
                                .foregroundStyle(.secondary)
                                .padding(.leading, 4)
                            TeslaTelemetryClusterView(telemetry: tel)
                        }
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .background(Color(.systemGroupedBackground))
            .navigationTitle("实时画面")
            .refreshable {
                await store.refreshAll()
            }
            .onAppear { applyJumpPreferences() }
            .onChange(of: store.livePreferredCameraId) { _, _ in applyJumpPreferences() }
            .onChange(of: store.livePreferMulti) { _, _ in applyJumpPreferences() }
        }
    }

    private func applyJumpPreferences() {
        isMultiMode = store.livePreferMulti
        if let cam = store.livePreferredCameraId {
            selectedCameraId = cam
        }
    }
}
