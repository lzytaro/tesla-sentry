import XCTest
@testable import Shaoying

final class TeslaSentryTests: XCTestCase {
    func testSixCameraSymmetricalOrdering() {
        let shuffled = [
            CameraInfo(id: "right", label: "右侧", order: 60),
            CameraInfo(id: "left_pillar", label: "左B柱", order: 30),
            CameraInfo(id: "front", label: "前视", order: 10),
            CameraInfo(id: "right_pillar", label: "右B柱", order: 40),
            CameraInfo(id: "left", label: "左侧", order: 50),
            CameraInfo(id: "back", label: "后视", order: 20),
        ]
        let ordered = CameraInfo.sorted(shuffled)
        XCTAssertEqual(ordered.map(\.id), ["front", "back", "left_pillar", "right_pillar", "left", "right"])
    }

    func testTelemetryPresenceAndHiding() {
        let empty = VideoTelemetry(
            timestamp: nil, speedKmh: nil, gear: nil, steeringAngle: nil,
            turnSignal: nil, brakeActive: nil, autopilotOn: nil, autopilotMode: nil,
            latitude: nil, longitude: nil, lights: nil
        )
        XCTAssertFalse(empty.hasData)

        let driving = VideoTelemetry(
            timestamp: nil, speedKmh: 18, gear: "D", steeringAngle: -14,
            turnSignal: "right", brakeActive: false, autopilotOn: false, autopilotMode: nil,
            latitude: 31.23, longitude: 121.47, lights: nil
        )
        XCTAssertTrue(driving.hasData)
        XCTAssertEqual(driving.formattedGPS, "31.23°N, 121.47°E")
    }

    func testPairingQRPayloadDecode() throws {
        let json = """
        {"v":1,"device_id":"f50-abc","vehicle":"Model Y","host":"f50.ts.net","ip":"100.92.18.7","port":8080,"code":"8492-3107"}
        """
        let payload = try JSONDecoder().decode(PairingQRPayload.self, from: Data(json.utf8))
        XCTAssertEqual(payload.code, "8492-3107")
        XCTAssertEqual(payload.preferredBaseURL, "http://100.92.18.7:8080")
    }

    func testPairingDeepLinkParse() throws {
        let url = try XCTUnwrap(URL(string: "shaoying://pair?host=100.64.0.10&port=8080&code=8492-3107"))
        let parsed = try XCTUnwrap(PairingDeepLink.parse(url))
        XCTAssertEqual(parsed.baseURL, "http://100.64.0.10:8080")
        XCTAssertEqual(parsed.code, "8492-3107")
    }

    @MainActor
    func testPlaybackQualityChannelResolution() throws {
        let fullURL = try XCTUnwrap(URL(string: "http://127.0.0.1:8080/api/v1/clips/c1/stream"))
        let previewURL = try XCTUnwrap(URL(string: "http://127.0.0.1:8080/api/v1/clips/c1/stream?quality=preview"))
        let channel = PlaybackChannel(
            id: "front",
            label: "前视",
            streamURL: fullURL,
            previewStreamURL: previewURL,
            clipId: "c1",
            recordedAt: nil,
            isTrigger: false
        )

        XCTAssertEqual(channel.effectiveURL(isMultiMode: true, quality: .smart, isPrimary: true), fullURL)
        XCTAssertEqual(channel.effectiveURL(isMultiMode: true, quality: .smart, isPrimary: false), previewURL)
        XCTAssertEqual(channel.effectiveURL(isMultiMode: true, quality: .full, isPrimary: false), fullURL)
        XCTAssertEqual(channel.effectiveURL(isMultiMode: true, quality: .preview, isPrimary: true), previewURL)
        XCTAssertEqual(channel.effectiveURL(isMultiMode: false, quality: .preview, isPrimary: false), fullURL)
        XCTAssertNil(MultiStreamQuality.smart.queryValue(isPrimary: true))
        XCTAssertEqual(MultiStreamQuality.smart.queryValue(isPrimary: false), "preview")
        XCTAssertNil(MultiStreamQuality.full.queryValue(isPrimary: false))
        XCTAssertEqual(MultiStreamQuality.preview.queryValue(isPrimary: true), "preview")

        let controller = MultiCameraPlaybackController()
        XCTAssertEqual(controller.streamQuality, .smart)
        controller.setStreamQuality(.full)
        XCTAssertEqual(controller.streamQuality, .full)
        controller.setStreamQuality(.preview)
        XCTAssertEqual(controller.streamQuality, .preview)
        XCTAssertEqual(MultiCameraPlaybackController.formatSpeed(0), "0 KB/s")
        XCTAssertEqual(MultiCameraPlaybackController.formatSpeed(420 * 1024), "420 KB/s")
        XCTAssertEqual(MultiCameraPlaybackController.formatSpeed(1.5 * 1024 * 1024), "1.5 MB/s")
        controller.teardown()
    }

    func testBufferMetricsAcceptsLeadingGOPKeyframeSnap() {
        // When seeking to 45.0s on a Tesla HW4 clip, AVPlayer may buffer from the next sync keyframe (e.g. 45.8s).
        let snapped = MultiCameraPlaybackController.computeBufferMetrics(
            ranges: [(start: 45.8, duration: 1.2)],
            at: 45.0
        )
        XCTAssertEqual(snapped.leadSec, 1.2, accuracy: 0.001)
        XCTAssertEqual(snapped.maxEndSec, 47.0, accuracy: 0.001)

        // When starting at 0.0s with an initial PTS offset of 0.52s, leadSec reflects actual buffered duration.
        let initialPTS = MultiCameraPlaybackController.computeBufferMetrics(
            ranges: [(start: 0.52, duration: 0.9)],
            at: 0.0
        )
        XCTAssertEqual(initialPTS.leadSec, 0.9, accuracy: 0.001)

        // Unrelated range far ahead (>1.6s) is still ignored for leadSec while tracking maxEndSec.
        let far = MultiCameraPlaybackController.computeBufferMetrics(
            ranges: [(start: 0.0, duration: 12.0)],
            at: 45.0
        )
        XCTAssertEqual(far.leadSec, 0.0, accuracy: 0.001)
        XCTAssertEqual(far.maxEndSec, 12.0, accuracy: 0.001)
    }
}
