import SwiftUI

struct OverviewView: View {
    @EnvironmentObject private var store: GatewayStore
    @State private var selectedEvent: EventGroup?

    private let coreGrid = [
        GridItem(.flexible(), spacing: 8),
        GridItem(.flexible(), spacing: 8),
    ]

    private var overviewCameras: [CameraInfo] {
        let all = store.availableCameras
        let coreIds = ["front", "back", "left", "right"]
        let core = coreIds.compactMap { id in all.first(where: { $0.id == id }) }
        return core.isEmpty ? Array(all.prefix(4)) : core
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    // Header status
                    HStack(alignment: .center) {
                        VStack(alignment: .leading, spacing: 4) {
                            Text(store.vehicleTitle)
                                .font(.system(size: 28, weight: .bold))
                            HStack(spacing: 6) {
                                Circle()
                                    .fill(store.isOnline ? Color.green : Color.red)
                                    .frame(width: 8, height: 8)
                                Text(store.isOnline ? "网关在线" : "设备离线")
                                    .font(.subheadline)
                                    .foregroundStyle(.secondary)
                                if store.isOnline {
                                    NetworkStatsPillView(
                                        speedText: store.networkSpeedText,
                                        speedBytesPerSec: store.networkSpeedBytesPerSec,
                                        latencyMs: store.networkLatencyMs
                                    )
                                }
                            }
                        }
                        Spacer()
                        MultiStreamQualityMenu(quality: $store.multiStreamQuality)
                    }

                    if let err = store.errorMessage, !store.isOnline {
                        HStack(spacing: 10) {
                            Image(systemName: "exclamationmark.triangle.fill")
                                .foregroundStyle(.red)
                            Text(err)
                                .font(.footnote)
                                .foregroundStyle(.primary)
                        }
                        .padding(12)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .background(Color.red.opacity(0.1))
                        .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
                    }

                    // 2x2 Core camera grid (stays compact even on 6-camera HW4 cars)
                    VStack(alignment: .trailing, spacing: 6) {
                        LazyVGrid(columns: coreGrid, spacing: 8) {
                            ForEach(overviewCameras) { cam in
                                let track = store.liveSession?.tracks.first(where: { $0.cameraId == cam.id })
                                let url: URL? = {
                                    if let cid = track?.clipId, !cid.isEmpty {
                                        let isPrimary = (cam.id == overviewCameras.first?.id)
                                        let q = store.multiStreamQuality.queryValue(isPrimary: isPrimary)
                                        return store.client?.streamURL(forClipId: cid, quality: q)
                                    }
                                    return track.flatMap { store.client?.resolveTrackURL($0) }
                                }()
                                Button {
                                    store.jumpToLive(cameraId: cam.id, multi: false)
                                } label: {
                                    CameraTileView(
                                        label: cam.label,
                                        streamURL: url,
                                        badgeText: cam.id == "front" ? (store.isOnline ? "LIVE" : nil) : nil,
                                        showLiveDot: true,
                                        recordedAt: track?.recordedAt,
                                        compactTimestamp: true,
                                        isActive: store.selectedTab == .overview && selectedEvent == nil
                                    )
                                }
                                .buttonStyle(.plain)
                            }
                        }

                        if store.availableCameras.count > 4 {
                            Button {
                                store.jumpToLive(cameraId: nil, multi: true)
                            } label: {
                                Text("查看全部 \(store.availableCameras.count) 路 ›")
                                    .font(.footnote.weight(.medium))
                                    .foregroundStyle(.blue)
                            }
                        }
                    }

                    // Conditional Tesla instrument telemetry (auto-hides completely when no data)
                    if let tel = store.latestTelemetry, tel.hasData {
                        VStack(alignment: .leading, spacing: 8) {
                            Text("视频遥测")
                                .font(.headline)
                            TeslaTelemetryClusterView(telemetry: tel)
                        }
                    }

                    // Recent Events
                    VStack(alignment: .leading, spacing: 8) {
                        Text("最近事件")
                            .font(.headline)

                        if store.events.isEmpty {
                            Text("暂无已索引视频事件")
                                .font(.subheadline)
                                .foregroundStyle(.secondary)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(14)
                                .background(Color(.systemBackground))
                                .clipShape(RoundedRectangle(cornerRadius: 13, style: .continuous))
                        } else {
                            VStack(spacing: 0) {
                                ForEach(Array(store.events.prefix(4).enumerated()), id: \.element.id) { idx, ev in
                                    Button {
                                        selectedEvent = ev
                                    } label: {
                                        EventRowCell(event: ev)
                                    }
                                    .buttonStyle(.plain)

                                    if idx < min(store.events.count, 4) - 1 {
                                        Divider().padding(.leading, 14)
                                    }
                                }
                            }
                            .background(Color(.systemBackground))
                            .clipShape(RoundedRectangle(cornerRadius: 13, style: .continuous))
                        }
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .background(Color(.systemGroupedBackground))
            .refreshable {
                await store.refreshAll()
            }
            .sheet(item: $selectedEvent) { ev in
                EventDetailView(event: ev)
            }
        }
    }
}

struct EventRowCell: View {
    let event: EventGroup

    private static let timeFormatter: DateFormatter = {
        let df = DateFormatter()
        df.dateStyle = .short
        df.timeStyle = .short
        return df
    }()

    var body: some View {
        HStack(spacing: 12) {
            ZStack {
                RoundedRectangle(cornerRadius: 8, style: .continuous)
                    .fill(Color(red: 0.18, green: 0.19, blue: 0.22))
                    .frame(width: 56, height: 36)
                Image(systemName: event.eventType == .sentry ? "shield.fill" : "video.fill")
                    .font(.system(size: 13))
                    .foregroundStyle(event.eventType == .sentry ? .red : .white.opacity(0.75))
            }

            VStack(alignment: .leading, spacing: 3) {
                Text(event.title)
                    .font(.system(size: 15, weight: .medium))
                    .foregroundStyle(.primary)
                Text("\(Self.timeFormatter.string(from: event.startAt)) · \(event.cameras.count) 路片段")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            Spacer()

            Image(systemName: "chevron.right")
                .font(.caption.weight(.semibold))
                .foregroundStyle(Color(.tertiaryLabel))
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 11)
        .contentShape(Rectangle())
    }
}
