import AVKit
import SwiftUI

struct EventDetailView: View {
    @EnvironmentObject private var store: GatewayStore
    @Environment(\.dismiss) private var dismiss

    let event: EventGroup

    @State private var activeCameraId: String
    @State private var isMultiView: Bool = false
    @State private var player: AVPlayer?

    init(event: EventGroup) {
        self.event = event
        _activeCameraId = State(initialValue: event.preferredCameraId)
    }

    private var activeClip: Clip? {
        event.clip(for: activeCameraId) ?? event.clips?.first
    }

    private var activeTelemetry: VideoTelemetry? {
        if let t = activeClip?.telemetry, t.hasData { return t }
        if let t = event.telemetry, t.hasData { return t }
        return nil
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 14) {
                    // Video viewport: Single AVPlayer with Tesla HUD OR Multi-camera grid
                    ZStack(alignment: .top) {
                        if isMultiView {
                            let cols = Array(repeating: GridItem(.flexible(), spacing: 2), count: event.orderedCameras.count > 4 ? 3 : 2)
                            LazyVGrid(columns: cols, spacing: 2) {
                                ForEach(event.orderedCameras) { cam in
                                    let clip = event.clip(for: cam.id)
                                    let url = clip.flatMap { store.client?.streamURL(forClipId: $0.id) }
                                    Button {
                                        activeCameraId = cam.id
                                        isMultiView = false
                                    } label: {
                                        CameraTileView(label: cam.label, streamURL: url, badgeText: nil, showLiveDot: false)
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                            .background(Color.black)
                        } else {
                            ZStack {
                                Color.black
                                if let player {
                                    VideoPlayer(player: player)
                                } else {
                                    ProgressView().tint(.white)
                                }
                            }
                            .aspectRatio(16.0 / 10.0, contentMode: .fit)

                            // Tesla Dashcam top-center frosted HUD (auto-hides if no telemetry)
                            TeslaVideoHUDView(telemetry: activeTelemetry)
                                .padding(.top, 10)
                        }
                    }
                    .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))

                    // Horizontal scrollable camera capsule switcher (adapts to 4 / 6 / N cameras)
                    ScrollView(.horizontal, showsIndicators: false) {
                        HStack(spacing: 8) {
                            ForEach(event.orderedCameras) { cam in
                                let isSelected = !isMultiView && cam.id == activeCameraId
                                let isTrigger = event.eventType == .sentry && cam.id == event.triggerCamera
                                Button {
                                    activeCameraId = cam.id
                                    isMultiView = false
                                } label: {
                                    HStack(spacing: 5) {
                                        if isTrigger {
                                            Circle()
                                                .fill(isSelected ? Color.white.opacity(0.85) : Color.red)
                                                .frame(width: 6, height: 6)
                                        }
                                        Text(cam.label)
                                            .font(.subheadline.weight(.medium))
                                    }
                                    .foregroundStyle(isSelected ? .white : .primary)
                                    .padding(.horizontal, 12)
                                    .padding(.vertical, 7)
                                    .background(isSelected ? Color.blue : Color(.systemBackground))
                                    .clipShape(RoundedRectangle(cornerRadius: 9, style: .continuous))
                                }
                                .buttonStyle(.plain)
                            }
                        }
                    }

                    // Tesla Instrument Cluster (auto-hides completely if no telemetry)
                    TeslaTelemetryClusterView(telemetry: activeTelemetry)

                    // Download / Share actions
                    if let clip = activeClip, let dlURL = store.client?.downloadURL(forClipId: clip.id) {
                        HStack(spacing: 10) {
                            ShareLink(item: dlURL) {
                                Label("分享片段", systemImage: "square.and.arrow.up")
                                    .font(.subheadline.weight(.medium))
                                    .frame(maxWidth: .infinity)
                                    .padding(.vertical, 11)
                                    .background(Color(.systemBackground))
                                    .clipShape(RoundedRectangle(cornerRadius: 11, style: .continuous))
                            }
                        }
                    }
                }
                .padding(16)
            }
            .background(Color(.systemGroupedBackground))
            .navigationTitle(event.title)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button(isMultiView ? "单路" : "多路") {
                        isMultiView.toggle()
                    }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("完成") { dismiss() }
                }
            }
            .onAppear { loadActiveClip() }
            .onChange(of: activeCameraId) { _, _ in loadActiveClip() }
            .onDisappear {
                player?.pause()
                player = nil
            }
        }
    }

    private func loadActiveClip() {
        player?.pause()
        guard let clip = activeClip, let url = store.client?.streamURL(forClipId: clip.id) else {
            player = nil
            return
        }
        let p = AVPlayer(url: url)
        p.play()
        player = p
    }
}
