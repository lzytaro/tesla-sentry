import SwiftUI

/// Dedicated playback timeline bar with real-time wall-clock timestamp, smooth scrubbing slider,
/// -10s / play-pause / +10s transport controls, and playback speed selector (0.5x..4x).
struct PlaybackControlBar: View {
    @ObservedObject var controller: MultiCameraPlaybackController
    var darkStyle: Bool = false
    var trailingButton: AnyView? = nil

    private var primaryFG: Color { darkStyle ? .white : .primary }
    private var secondaryFG: Color { darkStyle ? .white.opacity(0.75) : .secondary }
    private var surfaceBG: Color { darkStyle ? Color.black.opacity(0.72) : Color(.systemBackground) }

    var body: some View {
        VStack(spacing: 8) {
            // Row 1: Real wall-clock frame time + elapsed / total duration
            HStack(spacing: 8) {
                HStack(spacing: 5) {
                    Image(systemName: "clock")
                        .font(.system(size: 11, weight: .medium))
                        .foregroundStyle(secondaryFG)
                    Text(controller.formattedWallTime(compact: false, full: true) ?? formatClock(controller.currentTime))
                        .font(.system(size: 12.5, weight: .semibold, design: .monospaced))
                        .monospacedDigit()
                        .foregroundStyle(primaryFG)
                }

                Spacer(minLength: 4)

                if let markerSec = controller.eventMarkerOffsetSec {
                    Button {
                        controller.jumpToEventMarker()
                    } label: {
                        HStack(spacing: 4) {
                            Circle()
                                .fill(Color.red)
                                .frame(width: 6, height: 6)
                            Text("事件点 \(formatClock(markerSec))")
                                .font(.system(size: 10.5, weight: .semibold, design: .monospaced))
                                .monospacedDigit()
                        }
                        .foregroundStyle(darkStyle ? .white : .red)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 3)
                        .background(darkStyle ? Color.red.opacity(0.32) : Color.red.opacity(0.12))
                        .clipShape(Capsule())
                    }
                    .buttonStyle(.plain)
                }

                if let speed = controller.downloadSpeedText {
                    Text("↓ \(speed)")
                        .font(.system(size: 10.5, weight: .semibold, design: .monospaced))
                        .monospacedDigit()
                        .foregroundStyle(controller.downloadBytesPerSec < 1024 ? secondaryFG : (darkStyle ? .green : .blue))
                        .lineLimit(1)
                }

                if controller.isBarrierBuffering {
                    Text("缓冲 \(Int((controller.overallLoadProgress * 100).rounded()))%")
                        .font(.system(size: 11, weight: .semibold, design: .monospaced))
                        .monospacedDigit()
                        .foregroundStyle(.blue)
                }

                Text("\(formatClock(controller.currentTime)) / \(formatClock(controller.duration))")
                    .font(.system(size: 11.5, weight: .medium, design: .monospaced))
                    .monospacedDigit()
                    .foregroundStyle(secondaryFG)
            }

            // Row 2: Independent draggable timeline slider with real buffered-range track & red Sentry event pin
            ZStack(alignment: .leading) {
                GeometryReader { geo in
                    let thumbInset: CGFloat = 14
                    let trackWidth = max(1, geo.size.width - thumbInset * 2)
                    ZStack(alignment: .leading) {
                        Capsule()
                            .fill(darkStyle ? Color.white.opacity(0.16) : Color(.systemGray5))
                            .frame(height: 4)
                        Capsule()
                            .fill(darkStyle ? Color.white.opacity(0.42) : Color.blue.opacity(0.28))
                            .frame(width: max(0, geo.size.width * min(1, max(0, controller.bufferedFraction))), height: 4)

                        if let markerSec = controller.eventMarkerOffsetSec, controller.duration > 0 {
                            let ratio = min(1, max(0, markerSec / max(1, controller.duration)))
                            let xPos = thumbInset + trackWidth * ratio
                            ZStack {
                                Capsule()
                                    .fill(Color.red)
                                    .frame(width: 2.5, height: 14)
                                Circle()
                                    .fill(Color.red)
                                    .frame(width: 9, height: 9)
                                    .overlay(
                                        Circle()
                                            .stroke(darkStyle ? Color.black : Color.white, lineWidth: 1.5)
                                    )
                                    .shadow(color: Color.red.opacity(0.55), radius: 3)
                            }
                            .position(x: xPos, y: 14)
                        }
                    }
                    .frame(maxHeight: .infinity, alignment: .center)
                }
                .frame(height: 28)
                .allowsHitTesting(false)

                Slider(
                    value: Binding(
                        get: { min(controller.currentTime, max(1, controller.duration)) },
                        set: { newVal in
                            controller.scrub(to: newVal)
                        }
                    ),
                    in: 0...max(1, controller.duration),
                    onEditingChanged: { editing in
                        if editing {
                            controller.beginScrubbing()
                        } else {
                            controller.endScrubbing(at: controller.currentTime)
                        }
                    }
                )
                .tint(darkStyle ? .white : .blue)
            }

            // Row 3: Speed menu + (-10s / Play-Pause / +10s) + Optional trailing action
            HStack(spacing: 12) {
                Menu {
                    ForEach(MultiCameraPlaybackController.supportedRates, id: \.self) { rate in
                        Button {
                            controller.setRate(rate)
                        } label: {
                            HStack {
                                Text(formatRate(rate))
                                if abs(controller.playbackRate - rate) < 0.01 {
                                    Image(systemName: "checkmark")
                                }
                            }
                        }
                    }
                } label: {
                    let boosted = abs(controller.playbackRate - 1.0) > 0.01
                    Text(formatRate(controller.playbackRate))
                        .font(.system(size: 12.5, weight: .semibold, design: .rounded))
                        .monospacedDigit()
                        .foregroundStyle(boosted ? .white : primaryFG)
                        .padding(.horizontal, 10)
                        .padding(.vertical, 6)
                        .background(boosted ? Color.blue : (darkStyle ? Color.white.opacity(0.16) : Color(.secondarySystemBackground)))
                        .clipShape(Capsule())
                }
                .frame(minWidth: 56, alignment: .leading)

                Spacer()

                HStack(spacing: 22) {
                    Button {
                        controller.skip(by: -10)
                    } label: {
                        Image(systemName: "gobackward.10")
                            .font(.system(size: 19, weight: .medium))
                            .foregroundStyle(primaryFG)
                    }

                    Button {
                        controller.togglePlayPause()
                    } label: {
                        Image(systemName: controller.isPlaying ? "pause.fill" : "play.fill")
                            .font(.system(size: 18, weight: .semibold))
                            .foregroundStyle(darkStyle ? .black : .white)
                            .frame(width: 40, height: 40)
                            .background(darkStyle ? Color.white : Color.blue)
                            .clipShape(Circle())
                    }

                    Button {
                        controller.skip(by: 10)
                    } label: {
                        Image(systemName: "goforward.10")
                            .font(.system(size: 19, weight: .medium))
                            .foregroundStyle(primaryFG)
                    }
                }

                Spacer()

                if let trailingButton {
                    trailingButton
                        .frame(minWidth: 56, alignment: .trailing)
                } else {
                    Color.clear
                        .frame(width: 56, height: 1)
                }
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(surfaceBG)
        .clipShape(RoundedRectangle(cornerRadius: darkStyle ? 16 : 14, style: .continuous))
    }

    private func formatClock(_ sec: Double) -> String {
        let s = max(0, Int(sec.rounded()))
        return String(format: "%02d:%02d", s / 60, s % 60)
    }

    private func formatRate(_ rate: Float) -> String {
        if abs(rate - Float(Int(rate))) < 0.01 {
            return "\(Int(rate))×"
        }
        return String(format: "%.1f×", rate)
    }
}
