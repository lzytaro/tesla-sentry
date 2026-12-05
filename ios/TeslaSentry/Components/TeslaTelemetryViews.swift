import SwiftUI

/// Minimalist "哨影" geometric app mark (viewfinder frame + lens aperture + crimson sentry dot).
struct ShaoyingMarkView: View {
    var size: CGFloat = 44

    var body: some View {
        ZStack {
            RoundedRectangle(cornerRadius: size * 0.24, style: .continuous)
                .fill(LinearGradient(
                    colors: [Color(red: 0.17, green: 0.17, blue: 0.18), Color(red: 0.09, green: 0.09, blue: 0.10)],
                    startPoint: .top,
                    endPoint: .bottom
                ))
            Canvas { ctx, s in
                let w = s.width
                let pad = w * 0.24
                let arm = w * 0.14
                let r = w * 0.07
                let lw = max(1.8, w * 0.05)

                func corner(_ x1: CGFloat, _ y1: CGFloat, _ cx: CGFloat, _ cy: CGFloat, _ x2: CGFloat, _ y2: CGFloat) {
                    var p = Path()
                    p.move(to: CGPoint(x: x1, y: y1))
                    p.addQuadCurve(to: CGPoint(x: x2, y: y2), control: CGPoint(x: cx, y: cy))
                    ctx.stroke(p, with: .color(.white), style: StrokeStyle(lineWidth: lw, lineCap: .round))
                }
                corner(pad, pad + arm, pad, pad, pad + arm, pad)
                corner(w - pad - arm, pad, w - pad, pad, w - pad, pad + arm)
                corner(w - pad, w - pad - arm, w - pad, w - pad, w - pad - arm, w - pad)
                corner(pad + arm, w - pad, pad, w - pad, pad, w - pad - arm)

                let lr = w * 0.175
                let ring = Path(ellipseIn: CGRect(x: w / 2 - lr, y: w / 2 - lr, width: lr * 2, height: lr * 2))
                ctx.stroke(ring, with: .color(.white), lineWidth: lw)

                let pr = w * 0.088
                let pupil = Path(ellipseIn: CGRect(x: w / 2 - pr, y: w / 2 - pr, width: pr * 2, height: pr * 2))
                ctx.fill(pupil, with: .color(.white))

                let dr = w * 0.044
                let dot = Path(ellipseIn: CGRect(x: w * 0.68 - dr, y: w * 0.32 - dr, width: dr * 2, height: dr * 2))
                ctx.fill(dot, with: .color(Color(red: 1.0, green: 0.23, blue: 0.19)))
                _ = r
            }
        }
        .frame(width: size, height: size)
    }
}

/// Authentic 3-spoke Tesla steering wheel vector icon that rotates to the actual steering angle
/// and highlights in Tesla Blue when Autopilot is active.
struct TeslaSteeringWheelIcon: View {
    let angleDegrees: Double
    let autopilotActive: Bool
    var size: CGFloat = 34
    var tintColor: Color? = nil

    private var strokeColor: Color {
        if autopilotActive { return Color(red: 0.0, green: 0.478, blue: 1.0) }
        return tintColor ?? Color(.label).opacity(0.78)
    }

    var body: some View {
        Canvas { ctx, canvasSize in
            let w = canvasSize.width
            let h = canvasSize.height
            let c = CGPoint(x: w / 2, y: h / 2)
            let r = min(w, h) * 0.40
            let lineW = max(2.0, w * 0.075)

            // Outer rim
            let rim = Path(ellipseIn: CGRect(x: c.x - r, y: c.y - r, width: r * 2, height: r * 2))
            ctx.stroke(rim, with: .color(strokeColor), lineWidth: lineW)

            // Top crossbar spoke (gentle upward Tesla curve)
            var bar = Path()
            bar.move(to: CGPoint(x: c.x - r * 0.92, y: c.y - r * 0.14))
            bar.addQuadCurve(
                to: CGPoint(x: c.x + r * 0.92, y: c.y - r * 0.14),
                control: CGPoint(x: c.x, y: c.y - r * 0.34)
            )
            ctx.stroke(bar, with: .color(strokeColor), style: StrokeStyle(lineWidth: lineW * 0.92, lineCap: .round))

            // Bottom vertical spoke
            var stem = Path()
            stem.move(to: CGPoint(x: c.x, y: c.y + r * 0.12))
            stem.addLine(to: CGPoint(x: c.x, y: c.y + r * 0.94))
            ctx.stroke(stem, with: .color(strokeColor), style: StrokeStyle(lineWidth: lineW, lineCap: .round))

            // Center horn hub
            let hubR = r * 0.24
            let hub = Path(ellipseIn: CGRect(x: c.x - hubR, y: c.y - hubR, width: hubR * 2, height: hubR * 2))
            ctx.fill(hub, with: .color(strokeColor))
        }
        .frame(width: size, height: size)
        .rotationEffect(.degrees(angleDegrees))
        .shadow(color: autopilotActive ? Color.blue.opacity(0.35) : .clear, radius: 5)
        .animation(.easeInOut(duration: 0.2), value: angleDegrees)
    }
}

/// Tesla in-car instrument cluster card for iOS Overview, Live, and Event Detail.
/// Automatically hides completely when no telemetry data is present.
struct TeslaTelemetryClusterView: View {
    let telemetry: VideoTelemetry?

    var body: some View {
        if let t = telemetry, t.hasData {
            VStack(spacing: 10) {
                HStack(alignment: .center, spacing: 12) {
                    // Left: P R N D gear strip + turn signal / brake
                    VStack(alignment: .leading, spacing: 6) {
                        HStack(spacing: 4) {
                            ForEach(["P", "R", "N", "D"], id: \.self) { g in
                                let active = t.gear == g
                                Text(g)
                                    .font(.system(size: 13, weight: active ? .bold : .semibold))
                                    .foregroundStyle(active ? Color.primary : Color(.tertiaryLabel))
                                    .frame(width: 21, height: 24)
                                    .background(active ? Color(.systemGray5) : Color.clear)
                                    .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                            }
                        }

                        if t.turnSignal != nil || t.brakeActive == true {
                            HStack(spacing: 6) {
                                if t.turnSignal == "left" || t.turnSignal == "hazard" {
                                    Image(systemName: "arrowtriangle.left.fill")
                                        .font(.system(size: 11))
                                        .foregroundStyle(.green)
                                }
                                if t.turnSignal == "right" || t.turnSignal == "hazard" {
                                    Image(systemName: "arrowtriangle.right.fill")
                                        .font(.system(size: 11))
                                        .foregroundStyle(.green)
                                }
                                if t.brakeActive == true {
                                    Text("制动")
                                        .font(.system(size: 10.5, weight: .semibold))
                                        .foregroundStyle(.red)
                                        .padding(.horizontal, 6)
                                        .padding(.vertical, 2)
                                        .background(Color.red.opacity(0.12))
                                        .clipShape(Capsule())
                                }
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)

                    // Center: Big tabular speed readout
                    VStack(spacing: 2) {
                        Text(t.speedKmh.map { "\(Int($0.rounded()))" } ?? "--")
                            .font(.system(size: 34, weight: .semibold, design: .rounded))
                            .monospacedDigit()
                            .foregroundStyle(.primary)
                        Text("km/h")
                            .font(.system(size: 10.5, weight: .medium))
                            .foregroundStyle(.secondary)
                    }

                    // Right: Rotating Tesla steering wheel + exact degree angle
                    VStack(spacing: 3) {
                        TeslaSteeringWheelIcon(
                            angleDegrees: t.steeringAngle ?? 0,
                            autopilotActive: t.autopilotOn == true,
                            size: 34
                        )
                        Text(t.formattedSteeringAngle ?? "--°")
                            .font(.system(size: 11.5, weight: .semibold, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(t.steeringAngle != nil ? Color.primary : Color.secondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .trailing)
                }

                // Thin Tesla power / brake bar
                GeometryReader { geo in
                    ZStack(alignment: .leading) {
                        Capsule()
                            .fill(Color(.systemGray5))
                            .frame(height: 3)
                        if t.brakeActive == true {
                            Capsule()
                                .fill(Color.red)
                                .frame(width: geo.size.width * 0.24, height: 3)
                                .offset(x: geo.size.width * 0.26)
                        } else if let spd = t.speedKmh, spd > 0 {
                            let ratio = min(0.45, (spd / 120.0) * 0.45)
                            Capsule()
                                .fill(Color.primary)
                                .frame(width: geo.size.width * ratio, height: 3)
                                .offset(x: geo.size.width * 0.5)
                        }
                    }
                }
                .frame(height: 3)

                if t.autopilotDisplayLabel != nil || t.formattedGPS != nil {
                    Divider()
                    HStack {
                        if let apLabel = t.autopilotDisplayLabel {
                            Label(apLabel, systemImage: "steeringwheel")
                                .font(.system(size: 11.5, weight: .semibold))
                                .foregroundStyle(t.isAutopilotEngaged ? Color.blue : Color.secondary)
                        }
                        Spacer()
                        if let gps = t.formattedGPS {
                            Label(gps, systemImage: "location.fill")
                                .font(.system(size: 11))
                                .monospacedDigit()
                                .foregroundStyle(.secondary)
                        }
                    }
                }
            }
            .padding(14)
            .background(Color(.systemBackground))
            .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        }
    }
}

/// Top-center frosted translucent HUD pill floating over video playback (Tesla Dashcam style).
struct TeslaVideoHUDView: View {
    let telemetry: VideoTelemetry?

    var body: some View {
        if let t = telemetry, t.hasData {
            HStack(spacing: 11) {
                if t.turnSignal == "left" || t.turnSignal == "hazard" {
                    Image(systemName: "arrowtriangle.left.fill")
                        .font(.system(size: 11))
                        .foregroundStyle(.green)
                }

                if let gear = t.gear {
                    Text(gear)
                        .font(.system(size: 12, weight: .bold))
                        .foregroundStyle(.white)
                        .frame(width: 22, height: 22)
                        .background(Color.white.opacity(0.16))
                        .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
                }

                if let spd = t.speedKmh {
                    HStack(alignment: .firstTextBaseline, spacing: 3) {
                        Text("\(Int(spd.rounded()))")
                            .font(.system(size: 20, weight: .semibold, design: .rounded))
                            .monospacedDigit()
                            .foregroundStyle(.white)
                        Text("km/h")
                            .font(.system(size: 9.5, weight: .medium))
                            .foregroundStyle(.white.opacity(0.7))
                    }
                }

                if let deg = t.steeringAngle {
                    HStack(spacing: 4) {
                        TeslaSteeringWheelIcon(
                            angleDegrees: deg,
                            autopilotActive: t.isAutopilotEngaged,
                            size: 22,
                            tintColor: .white
                        )
                        Text(t.formattedSteeringAngle ?? "0.0°")
                            .font(.system(size: 11.5, weight: .semibold, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(.white)
                    }
                }

                if let apBadge = t.autopilotShortBadge {
                    Text(apBadge)
                        .font(.system(size: 10, weight: .bold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.blue.opacity(0.92))
                        .clipShape(Capsule())
                }

                if t.brakeActive == true {
                    Text("制动")
                        .font(.system(size: 10, weight: .bold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.red.opacity(0.85))
                        .clipShape(Capsule())
                }

                if t.turnSignal == "right" || t.turnSignal == "hazard" {
                    Image(systemName: "arrowtriangle.right.fill")
                        .font(.system(size: 11))
                        .foregroundStyle(.green)
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 6)
            .background(.ultraThinMaterial.opacity(0.95))
            .background(Color.black.opacity(0.55))
            .clipShape(Capsule())
            .overlay(Capsule().stroke(Color.white.opacity(0.15), lineWidth: 1))
        }
    }
}

/// Space-efficient single-row telemetry strip designed for dense multi-camera layouts.
struct TeslaCompactTelemetryStrip: View {
    let telemetry: VideoTelemetry?

    var body: some View {
        if let t = telemetry, t.hasData {
            HStack(spacing: 10) {
                // Gear
                HStack(spacing: 2) {
                    ForEach(["P", "R", "N", "D"], id: \.self) { g in
                        let active = t.gear == g
                        Text(g)
                            .font(.system(size: 11.5, weight: active ? .bold : .medium))
                            .foregroundStyle(active ? Color.primary : Color(.tertiaryLabel))
                            .frame(width: 17, height: 20)
                            .background(active ? Color(.systemGray5) : Color.clear)
                            .clipShape(RoundedRectangle(cornerRadius: 4, style: .continuous))
                    }
                }

                if t.turnSignal == "left" || t.turnSignal == "hazard" {
                    Image(systemName: "arrowtriangle.left.fill")
                        .font(.system(size: 10))
                        .foregroundStyle(.green)
                }
                if t.turnSignal == "right" || t.turnSignal == "hazard" {
                    Image(systemName: "arrowtriangle.right.fill")
                        .font(.system(size: 10))
                        .foregroundStyle(.green)
                }

                Spacer(minLength: 4)

                // Speed
                HStack(alignment: .firstTextBaseline, spacing: 3) {
                    Text(t.speedKmh.map { "\(Int($0.rounded()))" } ?? "--")
                        .font(.system(size: 20, weight: .bold, design: .rounded))
                        .monospacedDigit()
                    Text("km/h")
                        .font(.system(size: 10, weight: .medium))
                        .foregroundStyle(.secondary)
                }

                if let apBadge = t.autopilotShortBadge {
                    HStack(spacing: 3) {
                        Image(systemName: "steeringwheel")
                            .font(.system(size: 9.5, weight: .bold))
                        Text(apBadge)
                            .font(.system(size: 10, weight: .bold))
                    }
                    .foregroundStyle(.white)
                    .padding(.horizontal, 6)
                    .padding(.vertical, 2.5)
                    .background(Color.blue)
                    .clipShape(Capsule())
                }

                if t.brakeActive == true {
                    Text("制动")
                        .font(.system(size: 10, weight: .bold))
                        .foregroundStyle(.red)
                        .padding(.horizontal, 5)
                        .padding(.vertical, 2)
                        .background(Color.red.opacity(0.12))
                        .clipShape(Capsule())
                }

                Spacer(minLength: 4)

                // Steering wheel + numeric angle
                HStack(spacing: 5) {
                    TeslaSteeringWheelIcon(
                        angleDegrees: t.steeringAngle ?? 0,
                        autopilotActive: t.isAutopilotEngaged,
                        size: 22
                    )
                    Text(t.formattedSteeringAngle ?? "--°")
                        .font(.system(size: 12, weight: .semibold, design: .monospaced))
                        .monospacedDigit()
                        .foregroundStyle(.primary)
                }
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 8)
            .background(Color(.systemBackground))
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        }
    }
}
