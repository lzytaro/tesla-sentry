import AVFoundation
import Combine
import Darwin
import Foundation
import SwiftUI

enum MultiStreamQuality: String, CaseIterable, Identifiable {
    case smart
    case full
    case preview

    var id: String { rawValue }

    var shortLabel: String {
        switch self {
        case .smart: return "智能"
        case .full: return "原画"
        case .preview: return "省流"
        }
    }

    var menuLabel: String {
        switch self {
        case .smart: return "智能流畅（主路原画 + 辅路省流）"
        case .full: return "全路原画（36fps · 适合局域网）"
        case .preview: return "全路省流（低码率流畅 · 弱网）"
        }
    }

    /// Query parameter for Overview 2x2 tiles or a specific channel.
    func queryValue(isPrimary: Bool) -> String? {
        switch self {
        case .smart:
            return isPrimary ? nil : "preview"
        case .full:
            return nil
        case .preview:
            return "preview"
        }
    }
}

struct PlaybackChannel: Identifiable, Equatable {
    let id: String
    let label: String
    let streamURL: URL?
    var previewStreamURL: URL? = nil
    let clipId: String?
    let recordedAt: Date?
    let isTrigger: Bool

    func effectiveURL(isMultiMode: Bool, quality: MultiStreamQuality = .smart, isPrimary: Bool = false) -> URL? {
        if !isMultiMode {
            return streamURL ?? previewStreamURL
        }
        switch quality {
        case .smart:
            return isPrimary ? (streamURL ?? previewStreamURL) : (previewStreamURL ?? streamURL)
        case .full:
            return streamURL ?? previewStreamURL
        case .preview:
            return previewStreamURL ?? streamURL
        }
    }
}

enum ChannelPlaybackState: Equatable {
    case idle
    case connecting(Int)   // Elapsed seconds waiting for moov / first frame
    case buffering(Int)    // 0...99 real buffer percentage toward ready threshold
    case ready             // Buffered & holding at sync barrier (first frame visible)
    case playing
    case failed(String)
}

/// Non-blocking, primary-prioritized multi-camera AVPlayer controller.
/// - Three zero-transcode quality modes tuned for F50 cellular + Tailscale uplinks:
///   - `smart` (default): Primary focus camera streams full 36fps while auxiliary thumbnails stream
///     lossless 2fps keyframes (~9-10 Mbps total vs ~37 Mbps raw). Primary starts first with 100%
///     uplink priority and auxiliary tiles join asynchronously without ever blocking primary playback.
///   - `full`: All cameras stream full 36fps (ideal on local Wi-Fi / LAN).
///   - `preview`: All cameras stream lossless 2fps keyframes (ultra-low-bandwidth fallback).
/// - Zero KVO storms: polls lightly at 2 Hz with coalesced @Published updates so UI stays 60fps.
@MainActor
final class MultiCameraPlaybackController: ObservableObject {
    static let supportedRates: [Float] = [0.5, 1.0, 1.5, 2.0, 4.0]

    private static let barrierReleaseGraceSec: TimeInterval = 1.2
    private static let stallTimeoutSec: TimeInterval = 28 // Tolerant watchdog for cellular/Tailscale links
    private static let maxAutoRetries: Int = 2

    @Published var channels: [PlaybackChannel] = []
    @Published var selectedCameraId: String = "front"
    @Published var isMultiMode: Bool = true
    @Published var streamQuality: MultiStreamQuality = .smart
    @Published var isPlaying: Bool = true
    @Published var playbackRate: Float = 1.0
    @Published var currentTime: Double = 0
    @Published var duration: Double = 60
    @Published var eventMarkerAt: Date? = nil
    @Published var eventMarkerOffsetSec: Double? = nil
    @Published var currentTelemetry: VideoTelemetry?
    @Published var hasDynamicTimeline: Bool = false
    @Published var channelStates: [String: ChannelPlaybackState] = [:]

    /// Barrier synchronization & loading progress state exposed to UI (coalesced to prevent redraw floods)
    @Published var isBarrierBuffering: Bool = false
    @Published var overallLoadProgress: Double = 0
    @Published var readyChannelCount: Int = 0
    @Published var totalActiveChannelCount: Int = 0
    @Published var bufferingLabel: String? = nil
    @Published var bufferedFraction: Double = 0
    @Published var downloadBytesPerSec: Double = 0
    @Published var downloadSpeedText: String? = nil
    @Published var latencyMs: Int? = nil
    @Published var latencyText: String? = nil

    var loopPlayback: Bool = false
    var onClipEnded: (() -> Void)?

    private var players: [String: AVPlayer] = [:]
    private var loadedURLs: [String: URL] = [:]
    private var statusObservers: [String: NSKeyValueObservation] = [:]
    private var retryCounts: [String: Int] = [:]
    private var retryTasks: [String: Task<Void, Never>] = [:]
    private var lastLeadByChannel: [String: Double] = [:]
    private var lastProgressAt: [String: Date] = [:]
    private var startedConnectAt: [String: Date] = [:]
    private var pendingSeekSec: [String: Double] = [:]
    private var lastAccessLogBytes: [String: Int64] = [:]
    private var lastAccessLogSampleAt: Date = .distantPast
    private var speedSampler = NetworkInterfaceSpeedSampler()
    private var smoothedSpeedBps: Double = 0
    private var latencyClient: GatewayClient?
    private var latencyProbeTask: Task<Void, Never>?
    private var lastLatencyProbeAt: Date = .distantPast
    private var lastDriftSyncAt: Date = .distantPast
    private var lastBarrierReleaseAt: Date = .distantPast
    private var coordinatorTask: Task<Void, Never>?
    private var staggerTask: Task<Void, Never>?
    private var pendingSecondaryIds: Set<String> = []

    static func formatSpeed(_ bytesPerSec: Double) -> String {
        guard bytesPerSec.isFinite && bytesPerSec > 0 else { return "0 KB/s" }
        if bytesPerSec < 1024 {
            return bytesPerSec < 512 ? "0 KB/s" : "1 KB/s"
        }
        if bytesPerSec < 1_048_576 {
            return "\(Int((bytesPerSec / 1024).rounded())) KB/s"
        }
        return String(format: "%.1f MB/s", bytesPerSec / 1_048_576)
    }

    private var readyBufferLeadSec: Double {
        if !isMultiMode { return 0.5 }
        switch streamQuality {
        case .smart: return 0.5
        case .full: return 0.5
        case .preview: return 0.4
        }
    }

    private var lowBufferLeadSec: Double {
        if !isMultiMode { return 0.15 }
        switch streamQuality {
        case .smart: return 0.15
        case .full: return 0.18
        case .preview: return 0.12
        }
    }

    private var secondaryChannelsAreNonBlocking: Bool {
        isMultiMode && streamQuality == .smart
    }

    private var usesPrimaryPriorityStagger: Bool {
        false
    }

    private var masterCameraId: String?
    private var endObserver: NSObjectProtocol?
    private var isScrubbing: Bool = false
    private var timeline: [TimedTelemetry] = []
    private var fallbackTelemetry: VideoTelemetry?
    private var loadedTelemetryClipId: String?
    private var telemetryTask: Task<Void, Never>?

    var activeChannel: PlaybackChannel? {
        channels.first(where: { $0.id == selectedCameraId }) ?? channels.first
    }

    var primaryCameraId: String? {
        activeChannel?.id
    }

    var secondaryChannels: [PlaybackChannel] {
        let pid = primaryCameraId
        return channels.filter { $0.id != pid }
    }

    func isPrimaryCamera(_ cameraId: String) -> Bool {
        cameraId == primaryCameraId
    }

    func channelUsesFullStream(_ cameraId: String) -> Bool {
        if !isMultiMode { return true }
        switch streamQuality {
        case .smart: return isPrimaryCamera(cameraId)
        case .full: return true
        case .preview: return false
        }
    }

    var baseRecordedAt: Date? {
        activeChannel?.recordedAt ?? channels.compactMap(\.recordedAt).first
    }

    var currentRecordedDate: Date? {
        guard let base = baseRecordedAt else { return nil }
        let safe = currentTime.isFinite && currentTime >= 0 ? currentTime : 0
        return base.addingTimeInterval(safe)
    }

    func formattedWallTime(compact: Bool = false, full: Bool = true) -> String? {
        VideoTimestampFormat.string(base: baseRecordedAt, offsetSec: currentTime, compact: compact, full: full)
    }

    func player(for cameraId: String) -> AVPlayer? {
        players[cameraId]
    }

    func state(for cameraId: String) -> ChannelPlaybackState {
        channelStates[cameraId] ?? .idle
    }

    func configure(
        channels newChannels: [PlaybackChannel],
        client: GatewayClient?,
        fallbackTelemetry: VideoTelemetry?,
        loop: Bool,
        preservePosition: Bool = true,
        autoPlay: Bool = true,
        eventAt: Date? = nil,
        initialPositionSec: Double? = nil,
        streamQuality: MultiStreamQuality? = nil
    ) {
        self.loopPlayback = loop
        self.fallbackTelemetry = fallbackTelemetry
        self.eventMarkerAt = eventAt
        if let client {
            self.latencyClient = client
            probeLatencyIfDue(now: Date(), force: latencyMs == nil)
        }
        let qualityChanged: Bool
        if let streamQuality, self.streamQuality != streamQuality {
            self.streamQuality = streamQuality
            qualityChanged = true
        } else {
            qualityChanged = false
        }

        let urlsChanged = players.isEmpty || qualityChanged || newChannels.map { "\($0.id)=\($0.streamURL?.absoluteString ?? "")|\($0.previewStreamURL?.absoluteString ?? "")" }
            != self.channels.map { "\($0.id)=\($0.streamURL?.absoluteString ?? "")|\($0.previewStreamURL?.absoluteString ?? "")" }
        self.channels = newChannels

        if !newChannels.contains(where: { $0.id == selectedCameraId }), let first = newChannels.first {
            selectedCameraId = first.id
        }
        recomputeEventMarkerOffset()

        if urlsChanged {
            telemetryTask?.cancel()
            telemetryTask = nil
            loadedTelemetryClipId = nil
            timeline = []
            hasDynamicTimeline = false
            currentTelemetry = fallbackTelemetry

            if autoPlay {
                self.isPlaying = true
            }
            let resumeAt = initialPositionSec ?? (preservePosition ? currentTime : 0)
            rebuildPlayers(seekTo: resumeAt)
            loadTelemetryIfNeeded(client: client)
        } else {
            if autoPlay && !isPlaying {
                self.isPlaying = true
                resetWatchdogs()
                evaluateBarrierAndSync()
            }
            loadTelemetryIfNeeded(client: client)
        }
    }

    func jumpToEventMarker(leadInSec: Double = 5.0) {
        guard let marker = eventMarkerOffsetSec else { return }
        let target = max(0, marker - leadInSec)
        seek(to: target)
        if !isPlaying {
            play()
        }
    }

    private func recomputeEventMarkerOffset() {
        guard let evAt = eventMarkerAt, let base = baseRecordedAt else {
            setPublishedIfChanged(\.eventMarkerOffsetSec, nil)
            return
        }
        let off = evAt.timeIntervalSince(base)
        let upper = max(duration, 65)
        if off >= -1.0 && off <= upper + 2.0 {
            let clamped = max(0, min(max(1, duration), off))
            setPublishedIfChanged(\.eventMarkerOffsetSec, clamped)
        } else {
            setPublishedIfChanged(\.eventMarkerOffsetSec, nil)
        }
    }

    func setMultiMode(_ multi: Bool) {
        guard isMultiMode != multi else { return }
        isMultiMode = multi
        // Switching multi <-> single swaps active channel URLs seamlessly at currentTime.
        ensureActivePlayersMatchMode(seekTo: currentTime)
        rebindEndObserver()
        resetWatchdogs()
        evaluateBarrierAndSync()
    }

    func setStreamQuality(_ quality: MultiStreamQuality) {
        guard streamQuality != quality else { return }
        streamQuality = quality
        if isMultiMode {
            ensureActivePlayersMatchMode(seekTo: currentTime)
            rebindEndObserver()
            resetWatchdogs()
            evaluateBarrierAndSync()
        }
    }

    func selectCamera(_ cameraId: String) {
        guard selectedCameraId != cameraId else { return }
        selectedCameraId = cameraId
        ensureActivePlayersMatchMode(seekTo: currentTime)
        rebindEndObserver()
        resetWatchdogs()
        evaluateBarrierAndSync()
    }

    func togglePlayPause() {
        if isPlaying {
            pause()
        } else {
            play()
        }
    }

    func play() {
        if currentTime >= max(1, duration) - 0.3 {
            seek(to: 0)
        }
        isPlaying = true
        resetWatchdogs()
        evaluateBarrierAndSync()
    }

    func pause() {
        isPlaying = false
        setPublishedIfChanged(\.isBarrierBuffering, false)
        setPublishedIfChanged(\.bufferingLabel, nil)
        setPublishedIfChanged(\.downloadBytesPerSec, 0)
        setPublishedIfChanged(\.downloadSpeedText, nil)
        smoothedSpeedBps = 0
        for p in players.values where p.rate != 0 {
            p.pause()
        }
        var nextStates = channelStates
        for id in activeCameraIds {
            if case .playing = nextStates[id] {
                nextStates[id] = .idle
            }
        }
        if nextStates != channelStates {
            channelStates = nextStates
        }
    }

    func setRate(_ rate: Float) {
        playbackRate = rate
        if isPlaying && !isBarrierBuffering {
            for id in healthyActiveCameraIds {
                guard let p = players[id], p.currentItem?.status == .readyToPlay else { continue }
                if case .playing = channelStates[id] {
                    p.rate = rate
                }
            }
        }
    }

    func beginScrubbing() {
        isScrubbing = true
        for p in players.values where p.rate != 0 {
            p.pause()
        }
    }

    func scrub(to seconds: Double) {
        let clamped = max(0, min(max(1, duration), seconds))
        currentTime = clamped
        updateTelemetryForTime(clamped)
        seekActivePlayers(to: clamped, exact: true)
    }

    func endScrubbing(at seconds: Double) {
        scrub(to: seconds)
        isScrubbing = false
        resetWatchdogs()
        if isPlaying {
            evaluateBarrierAndSync()
        }
    }

    func seek(to seconds: Double) {
        let clamped = max(0, min(max(1, duration), seconds))
        currentTime = clamped
        updateTelemetryForTime(clamped)
        seekActivePlayers(to: clamped, exact: true)
        resetWatchdogs()
        if isPlaying {
            evaluateBarrierAndSync()
        }
    }

    func skip(by delta: Double) {
        seek(to: currentTime + delta)
    }

    func retryChannel(_ cameraId: String) {
        guard let ch = channels.first(where: { $0.id == cameraId }),
              let url = ch.effectiveURL(isMultiMode: isMultiMode, quality: streamQuality, isPrimary: isPrimaryCamera(cameraId)) else { return }
        pendingSecondaryIds.remove(cameraId)
        retryCounts[cameraId] = 0
        rebuildSinglePlayer(cameraId: cameraId, url: url, seekTo: currentTime)
        rebindEndObserver()
        evaluateBarrierAndSync()
    }

    func retryAllFailed() {
        for ch in channels {
            if case .failed = state(for: ch.id) {
                retryChannel(ch.id)
            }
        }
    }

    func teardown() {
        coordinatorTask?.cancel()
        coordinatorTask = nil
        staggerTask?.cancel()
        staggerTask = nil
        pendingSecondaryIds.removeAll()
        telemetryTask?.cancel()
        telemetryTask = nil
        latencyProbeTask?.cancel()
        latencyProbeTask = nil
        lastLatencyProbeAt = .distantPast
        latencyMs = nil
        latencyText = nil
        for t in retryTasks.values { t.cancel() }
        retryTasks.removeAll()
        statusObservers.removeAll()
        removeEndObserver()
        for p in players.values {
            p.pause()
            p.replaceCurrentItem(with: nil)
        }
        players.removeAll()
        loadedURLs.removeAll()
        channelStates.removeAll()
        retryCounts.removeAll()
        lastLeadByChannel.removeAll()
        lastProgressAt.removeAll()
        startedConnectAt.removeAll()
        pendingSeekSec.removeAll()
        lastAccessLogBytes.removeAll()
        lastAccessLogSampleAt = .distantPast
        speedSampler.reset()
        smoothedSpeedBps = 0
        lastBarrierReleaseAt = .distantPast
        isBarrierBuffering = false
        bufferingLabel = nil
        overallLoadProgress = 0
        bufferedFraction = 0
        downloadBytesPerSec = 0
        downloadSpeedText = nil
        masterCameraId = nil
    }

    // MARK: - Internal Coordination & Sync Barrier

    private var expectedActiveChannels: [PlaybackChannel] {
        if isMultiMode {
            return channels.filter {
                $0.effectiveURL(isMultiMode: true, quality: streamQuality, isPrimary: isPrimaryCamera($0.id)) != nil
            }
        }
        if let active = activeChannel,
           active.effectiveURL(isMultiMode: false, quality: streamQuality, isPrimary: true) != nil {
            return [active]
        }
        if let first = channels.first(where: { $0.effectiveURL(isMultiMode: false, quality: streamQuality, isPrimary: true) != nil }) {
            return [first]
        }
        return []
    }

    private var activeCameraIds: [String] {
        expectedActiveChannels.compactMap { players[$0.id] != nil ? $0.id : nil }
    }

    private var healthyActiveCameraIds: [String] {
        activeCameraIds.filter { id in
            if case .failed = channelStates[id] { return false }
            return true
        }
    }

    private func resetWatchdogs() {
        let now = Date()
        for ch in expectedActiveChannels {
            lastProgressAt[ch.id] = now
            if startedConnectAt[ch.id] == nil {
                startedConnectAt[ch.id] = now
            }
        }
    }

    private func ensureActivePlayersMatchMode(seekTo startSec: Double) {
        staggerTask?.cancel()
        staggerTask = nil
        pendingSecondaryIds.removeAll()

        let targets = orderedTargetsPrimaryFirst()
        let activeSet = Set(targets.map(\.id))

        // Pause & free inactive players when going to single mode so the single 36fps stream gets 100% bandwidth!
        if !isMultiMode {
            for (id, p) in players where !activeSet.contains(id) {
                removePlayer(id: id, player: p)
            }
        }

        let now = Date()
        var shouldDeferSecondary = false

        for ch in targets {
            let isPrimary = isPrimaryCamera(ch.id)
            guard let desiredURL = ch.effectiveURL(isMultiMode: isMultiMode, quality: streamQuality, isPrimary: isPrimary) else { continue }
            if loadedURLs[ch.id] == desiredURL, let existing = players[ch.id] {
                if existing.currentItem?.status == .readyToPlay {
                    let secs = CMTimeGetSeconds(existing.currentTime())
                    if !secs.isFinite || abs(secs - startSec) > 0.3 {
                        let target = CMTime(seconds: startSec, preferredTimescale: 600)
                        existing.seek(to: target, toleranceBefore: CMTime(seconds: 0.2, preferredTimescale: 600), toleranceAfter: CMTime(seconds: 0.2, preferredTimescale: 600))
                    }
                } else if isPrimary && usesPrimaryPriorityStagger {
                    shouldDeferSecondary = true
                }
                continue
            }

            if !isPrimary && shouldDeferSecondary {
                if let old = players[ch.id] {
                    removePlayer(id: ch.id, player: old)
                }
                pendingSecondaryIds.insert(ch.id)
                channelStates[ch.id] = .connecting(0)
                continue
            }

            retryCounts[ch.id] = 0
            lastProgressAt[ch.id] = now
            startedConnectAt[ch.id] = now
            rebuildSinglePlayer(cameraId: ch.id, url: desiredURL, seekTo: startSec)
            if isPrimary && usesPrimaryPriorityStagger {
                shouldDeferSecondary = true
            }
        }

        scheduleStaggerFallbackIfNeeded()
        isBarrierBuffering = isPlaying
    }

    private func rebuildPlayers(seekTo startSec: Double) {
        staggerTask?.cancel()
        staggerTask = nil
        pendingSecondaryIds.removeAll()
        removeEndObserver()

        let targets = orderedTargetsPrimaryFirst()
        let keepIds = Set(targets.map(\.id))
        for (id, p) in players where !keepIds.contains(id) {
            removePlayer(id: id, player: p)
        }

        currentTime = startSec
        isBarrierBuffering = isPlaying
        overallLoadProgress = 0
        bufferedFraction = 0

        let now = Date()
        var nextStates = channelStates
        var shouldDeferSecondary = false

        for ch in targets {
            let isPrimary = isPrimaryCamera(ch.id)
            guard let url = ch.effectiveURL(isMultiMode: isMultiMode, quality: streamQuality, isPrimary: isPrimary) else { continue }
            nextStates[ch.id] = .connecting(0)

            if !isPrimary && shouldDeferSecondary {
                if let old = players[ch.id] {
                    removePlayer(id: ch.id, player: old)
                }
                pendingSecondaryIds.insert(ch.id)
                continue
            }

            retryCounts[ch.id] = 0
            lastProgressAt[ch.id] = now
            startedConnectAt[ch.id] = now
            if loadedURLs[ch.id] != url || players[ch.id] == nil {
                rebuildSinglePlayer(cameraId: ch.id, url: url, seekTo: startSec)
            }
            if isPrimary && usesPrimaryPriorityStagger {
                shouldDeferSecondary = true
            }
        }
        channelStates = nextStates

        scheduleStaggerFallbackIfNeeded()
        rebindEndObserver()
        startCoordinatorLoop()
        evaluateBarrierAndSync()
    }

    private func orderedTargetsPrimaryFirst() -> [PlaybackChannel] {
        let targets = expectedActiveChannels
        guard let pid = primaryCameraId else { return targets }
        return targets.sorted { lhs, rhs in
            if lhs.id == pid { return true }
            if rhs.id == pid { return false }
            return false
        }
    }

    private func scheduleStaggerFallbackIfNeeded() {
        guard !pendingSecondaryIds.isEmpty else { return }
        staggerTask?.cancel()
        staggerTask = Task { @MainActor [weak self] in
            try? await Task.sleep(nanoseconds: 1_200_000_000)
            guard !Task.isCancelled, let self else { return }
            self.launchPendingSecondaryPlayers()
        }
    }

    private func launchPendingSecondaryPlayers() {
        staggerTask?.cancel()
        staggerTask = nil
        guard !pendingSecondaryIds.isEmpty else { return }
        let idsToLaunch = pendingSecondaryIds
        pendingSecondaryIds.removeAll()

        let now = Date()
        for ch in expectedActiveChannels where idsToLaunch.contains(ch.id) {
            let isPrimary = isPrimaryCamera(ch.id)
            guard let url = ch.effectiveURL(isMultiMode: isMultiMode, quality: streamQuality, isPrimary: isPrimary) else { continue }
            retryCounts[ch.id] = 0
            lastProgressAt[ch.id] = now
            startedConnectAt[ch.id] = now
            rebuildSinglePlayer(cameraId: ch.id, url: url, seekTo: currentTime)
        }
        evaluateBarrierAndSync()
    }

    private func removePlayer(id: String, player: AVPlayer) {
        retryTasks[id]?.cancel()
        retryTasks.removeValue(forKey: id)
        statusObservers.removeValue(forKey: id)
        player.pause()
        player.replaceCurrentItem(with: nil)
        players.removeValue(forKey: id)
        loadedURLs.removeValue(forKey: id)
        channelStates.removeValue(forKey: id)
        lastLeadByChannel.removeValue(forKey: id)
        lastProgressAt.removeValue(forKey: id)
        startedConnectAt.removeValue(forKey: id)
        pendingSeekSec.removeValue(forKey: id)
        lastAccessLogBytes.removeValue(forKey: id)
    }

    private func rebuildSinglePlayer(cameraId: String, url: URL, seekTo startSec: Double) {
        retryTasks[cameraId]?.cancel()
        retryTasks.removeValue(forKey: cameraId)
        statusObservers.removeValue(forKey: cameraId)
        players[cameraId]?.pause()
        players[cameraId]?.replaceCurrentItem(with: nil)

        let asset = AVURLAsset(url: url, options: [
            AVURLAssetPreferPreciseDurationAndTimingKey: false
        ])
        let item = AVPlayerItem(asset: asset)
        item.canUseNetworkResourcesForLiveStreamingWhilePaused = true
        if !isMultiMode {
            item.preferredForwardBufferDuration = 4.0
        } else {
            switch streamQuality {
            case .smart:
                item.preferredForwardBufferDuration = isPrimaryCamera(cameraId) ? 2.0 : 1.0
            case .full:
                item.preferredForwardBufferDuration = 1.5
            case .preview:
                item.preferredForwardBufferDuration = 2.0
            }
        }

        let p = AVPlayer(playerItem: item)
        p.isMuted = true
        p.actionAtItemEnd = .none
        p.automaticallyWaitsToMinimizeStalling = true

        players[cameraId] = p
        loadedURLs[cameraId] = url
        lastLeadByChannel[cameraId] = 0
        lastAccessLogBytes[cameraId] = 0
        let now = Date()
        lastProgressAt[cameraId] = now
        startedConnectAt[cameraId] = now

        if startSec > 0.25 {
            pendingSeekSec[cameraId] = startSec
        } else {
            pendingSeekSec.removeValue(forKey: cameraId)
            // Start prefetching immediately when playing so iOS AVPlayer never stalls in paused-no-download state!
            if isPlaying && !isScrubbing {
                startPlayerDownloading(p)
            }
        }

        statusObservers[cameraId] = item.observe(\.status, options: [.new]) { [weak self] observedItem, _ in
            let status = observedItem.status
            let errMsg = observedItem.error?.localizedDescription
            Task { @MainActor [weak self] in
                guard let self, let player = self.players[cameraId], player.currentItem === observedItem else { return }
                switch status {
                case .readyToPlay:
                    self.retryCounts[cameraId] = 0
                    self.lastProgressAt[cameraId] = Date()
                    let d = CMTimeGetSeconds(observedItem.duration)
                    if d.isFinite && d > 0 {
                        self.duration = d
                        self.recomputeEventMarkerOffset()
                    }
                    if let targetSec = self.pendingSeekSec[cameraId], targetSec > 0.25 {
                        let clamped = (d.isFinite && d > 0) ? min(max(0, targetSec), max(0, d - 0.3)) : targetSec
                        self.pendingSeekSec[cameraId] = clamped
                        let cm = CMTime(seconds: clamped, preferredTimescale: 600)
                        // Snap fast to nearest GOP keyframe chunk (1.0s before / 0.5s after) so initial seek
                        // does not stall decoding 30 preceding H.265 P-frames before rendering!
                        let tolBefore = CMTime(seconds: 1.0, preferredTimescale: 600)
                        let tolAfter = CMTime(seconds: 0.5, preferredTimescale: 600)
                        player.seek(to: cm, toleranceBefore: tolBefore, toleranceAfter: tolAfter) { [weak self] _ in
                            Task { @MainActor [weak self] in
                                guard let self, let curP = self.players[cameraId], curP === player else { return }
                                self.pendingSeekSec.removeValue(forKey: cameraId)
                                self.lastProgressAt[cameraId] = Date()
                                if self.isPlaying && !self.isScrubbing {
                                    self.startPlayerDownloading(curP)
                                }
                                if self.isPrimaryCamera(cameraId) {
                                    self.launchPendingSecondaryPlayers()
                                }
                                self.evaluateBarrierAndSync()
                            }
                        }
                        // Start streaming forward immediately from the queued seek target rather than
                        // sitting at rate=0 (which only fetches a single paused scrub frame on HTTP MP4).
                        if self.isPlaying && !self.isScrubbing {
                            self.startPlayerDownloading(player)
                        }
                    } else {
                        self.pendingSeekSec.removeValue(forKey: cameraId)
                        if self.isPlaying && !self.isScrubbing {
                            self.startPlayerDownloading(player)
                        }
                        if self.isPrimaryCamera(cameraId) {
                            self.launchPendingSecondaryPlayers()
                        }
                        self.evaluateBarrierAndSync()
                    }
                case .failed:
                    self.pendingSeekSec.removeValue(forKey: cameraId)
                    if self.isPrimaryCamera(cameraId) {
                        self.launchPendingSecondaryPlayers()
                    }
                    self.handlePlayerFailure(cameraId: cameraId, url: url, reason: errMsg ?? "视频流加载失败")
                default:
                    break
                }
            }
        }
    }

    private func startPlayerDownloading(_ player: AVPlayer) {
        if abs(player.rate - playbackRate) > 0.01 || player.timeControlStatus == .paused {
            if playbackRate == 1.0 {
                player.play()
            } else {
                player.rate = playbackRate
            }
        }
    }

    private func handlePlayerFailure(cameraId: String, url: URL, reason: String) {
        let attempts = retryCounts[cameraId] ?? 0
        if attempts < Self.maxAutoRetries {
            retryCounts[cameraId] = attempts + 1
            channelStates[cameraId] = .connecting(0)
            lastProgressAt[cameraId] = Date()
            retryTasks[cameraId]?.cancel()
            let delayNs: UInt64 = attempts == 0 ? 1_200_000_000 : 2_200_000_000
            retryTasks[cameraId] = Task { @MainActor [weak self] in
                try? await Task.sleep(nanoseconds: delayNs)
                guard !Task.isCancelled, let self, self.loadedURLs[cameraId] == url else { return }
                self.rebuildSinglePlayer(cameraId: cameraId, url: url, seekTo: self.currentTime)
                self.rebindEndObserver()
                self.evaluateBarrierAndSync()
            }
        } else {
            channelStates[cameraId] = .failed("加载失败")
            evaluateBarrierAndSync()
        }
    }

    private func startCoordinatorLoop() {
        coordinatorTask?.cancel()
        coordinatorTask = Task { @MainActor [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 500_000_000)
                guard !Task.isCancelled, let self else { break }
                self.coordinatorTick()
            }
        }
    }

    private func coordinatorTick() {
        let now = Date()
        sampleTransferSpeed(now: now)
        probeLatencyIfDue(now: now, force: false)
        guard !isScrubbing else { return }

        if isPlaying && !isBarrierBuffering, let mid = pickMasterCameraId(), let master = players[mid], master.currentItem?.status == .readyToPlay {
            let secs = CMTimeGetSeconds(master.currentTime())
            if secs.isFinite && secs >= 0 {
                currentTime = secs
                updateTelemetryForTime(secs)
            }
        }

        evaluateBarrierAndSync()
    }

    private func sampleTransferSpeed(now: Date) {
        let dt = now.timeIntervalSince(lastAccessLogSampleAt)
        var accessLogDeltaBytes: Int64 = 0
        var observedBitrateSum: Double = 0

        for id in activeCameraIds {
            guard let item = players[id]?.currentItem, let events = item.accessLog()?.events, !events.isEmpty else {
                continue
            }
            let totalBytes = events.reduce(Int64(0)) { $0 + max(0, $1.numberOfBytesTransferred) }
            let prev = lastAccessLogBytes[id] ?? 0
            if totalBytes > prev {
                accessLogDeltaBytes += (totalBytes - prev)
                lastAccessLogBytes[id] = totalBytes
                lastProgressAt[id] = now
            } else if prev == 0 && totalBytes > 0 {
                lastAccessLogBytes[id] = totalBytes
            }
            if let last = events.last, last.observedBitrate > 0, last.observedBitrate.isFinite {
                observedBitrateSum += last.observedBitrate
            }
        }
        lastAccessLogSampleAt = now

        let ifaceBps = speedSampler.sampleBytesPerSec(now: now)
        var instantBps: Double = 0

        if dt > 0.1 && dt < 5.0 && accessLogDeltaBytes > 0 {
            instantBps = Double(accessLogDeltaBytes) / dt
        } else if ifaceBps > 0 {
            instantBps = ifaceBps
        } else if observedBitrateSum > 0 && isBarrierBuffering {
            instantBps = observedBitrateSum / 8.0
        }

        if !isPlaying {
            smoothedSpeedBps = 0
            setPublishedIfChanged(\.downloadBytesPerSec, 0)
            setPublishedIfChanged(\.downloadSpeedText, nil)
            return
        }

        if smoothedSpeedBps <= 0 {
            smoothedSpeedBps = instantBps
        } else {
            smoothedSpeedBps = instantBps * 0.65 + smoothedSpeedBps * 0.35
        }
        let rounded = smoothedSpeedBps < 512 ? 0 : smoothedSpeedBps
        setPublishedIfChanged(\.downloadBytesPerSec, rounded)
        setPublishedIfChanged(\.downloadSpeedText, Self.formatSpeed(rounded))
    }

    private func probeLatencyIfDue(now: Date, force: Bool) {
        guard let client = latencyClient else { return }
        if !force && now.timeIntervalSince(lastLatencyProbeAt) < 3.0 {
            return
        }
        guard latencyProbeTask == nil else { return }
        lastLatencyProbeAt = now
        latencyProbeTask = Task { @MainActor [weak self] in
            let ms = await client.measureLatencyMs(timeoutSec: 3.5)
            guard let self, !Task.isCancelled else { return }
            self.latencyProbeTask = nil
            self.setPublishedIfChanged(\.latencyMs, ms)
            self.setPublishedIfChanged(\.latencyText, ms.map { "\($0) ms" } ?? "超时")
        }
    }

    private func evaluateBarrierAndSync() {
        let targets = expectedActiveChannels
        let expectedIds = targets.map(\.id)
        setPublishedIfChanged(\.totalActiveChannelCount, expectedIds.count)

        let activeSet = Set(expectedIds)
        for (id, p) in players where !activeSet.contains(id) {
            if p.rate != 0 { p.pause() }
        }

        guard !expectedIds.isEmpty else {
            setPublishedIfChanged(\.isBarrierBuffering, false)
            setPublishedIfChanged(\.bufferingLabel, nil)
            setPublishedIfChanged(\.overallLoadProgress, 0)
            setPublishedIfChanged(\.readyChannelCount, 0)
            return
        }

        let now = Date()
        let nearEnd = currentTime >= max(1, duration) - 1.5
        let inReleaseGrace = now.timeIntervalSince(lastBarrierReleaseAt) < Self.barrierReleaseGraceSec
        let readyLead = readyBufferLeadSec
        let lowLead = lowBufferLeadSec
        let nonBlockingAux = secondaryChannelsAreNonBlocking
        let primaryId = primaryCameraId
        var readyCount = 0
        var progressSum = 0.0
        var minTimelineBuf = 1.0
        var healthyCount = 0
        var laggingLabel: String?
        var nextStates = channelStates
        var chReadyMap: [String: Bool] = [:]
        var primaryProgress = 0.0
        var primaryTimelineBuf = 0.0
        var primaryHealthy = false
        var primaryReady = false

        for ch in targets {
            let id = ch.id
            let isPrimary = (id == primaryId)
            if case .failed = nextStates[id] {
                continue
            }
            healthyCount += 1
            if isPrimary { primaryHealthy = true }

            if pendingSecondaryIds.contains(id) {
                lastProgressAt[id] = now
                nextStates[id] = .connecting(0)
                chReadyMap[id] = false
                progressSum += 0.08
                if !nonBlockingAux {
                    minTimelineBuf = 0
                    if laggingLabel == nil { laggingLabel = ch.label }
                }
                continue
            }

            guard let p = players[id], let item = p.currentItem else {
                let sec = max(0, Int(now.timeIntervalSince(startedConnectAt[id] ?? now)))
                nextStates[id] = .connecting(sec)
                chReadyMap[id] = false
                progressSum += 0.05
                if isPrimary { primaryProgress = 0.05; primaryTimelineBuf = 0 }
                if !nonBlockingAux {
                    minTimelineBuf = 0
                    if laggingLabel == nil { laggingLabel = ch.label }
                }
                continue
            }

            if item.status != .readyToPlay {
                let lastProg = lastProgressAt[id] ?? now
                if isPlaying && now.timeIntervalSince(lastProg) >= Self.stallTimeoutSec {
                    p.pause()
                    nextStates[id] = .failed("连接超时")
                    chReadyMap[id] = false
                    healthyCount -= 1
                    if isPrimary { primaryHealthy = false }
                    continue
                }
                let elapsed = max(0, Int(now.timeIntervalSince(startedConnectAt[id] ?? now)))
                nextStates[id] = .connecting(elapsed)
                chReadyMap[id] = false
                progressSum += 0.12
                if isPrimary { primaryProgress = 0.12; primaryTimelineBuf = 0 }
                if !nonBlockingAux {
                    minTimelineBuf = 0
                    if laggingLabel == nil { laggingLabel = ch.label }
                }
                continue
            }

            // item.status == .readyToPlay: safe to inspect duration & loadedTimeRanges on MainActor.
            let playerSec = CMTimeGetSeconds(p.currentTime())
            var seekPendingTarget = pendingSeekSec[id]
            if let st = seekPendingTarget, playerSec.isFinite, abs(playerSec - st) <= 1.6 {
                let (leadNearTarget, _) = bufferMetrics(for: item, at: st)
                if leadNearTarget >= 0.2 || p.timeControlStatus == .playing {
                    pendingSeekSec.removeValue(forKey: id)
                    seekPendingTarget = nil
                }
            }
            let evalTime: Double
            if let seekPendingTarget {
                evalTime = seekPendingTarget
            } else if playerSec.isFinite && playerSec >= 0 {
                evalTime = playerSec
            } else {
                evalTime = currentTime
            }
            let (leadAtPlayer, maxEndA) = bufferMetrics(for: item, at: evalTime)
            let (leadAtMaster, maxEndB) = bufferMetrics(for: item, at: currentTime)
            let leadSec = seekPendingTarget != nil ? leadAtPlayer : max(leadAtPlayer, leadAtMaster)
            let maxEndSec = max(maxEndA, maxEndB)
            let prevLead = lastLeadByChannel[id] ?? 0
            let activelyDownloading = (downloadBytesPerSec >= 16_384 && p.timeControlStatus != .paused)
            if seekPendingTarget != nil || leadSec > prevLead + 0.05 || p.timeControlStatus == .playing || activelyDownloading {
                lastProgressAt[id] = now
            }
            lastLeadByChannel[id] = leadSec

            let d = CMTimeGetSeconds(item.duration)
            let itemDur = (d.isFinite && d > 0) ? d : max(1, duration)
            let chBufFrac = min(1.0, maxEndSec / itemDur)
            if isPrimary { primaryTimelineBuf = chBufFrac }
            if !nonBlockingAux {
                minTimelineBuf = min(minTimelineBuf, chBufFrac)
            }

            let chReadyLead = (nonBlockingAux && !isPrimary) ? 0.4 : readyLead
            let chLowLead = (nonBlockingAux && !isPrimary) ? 0.12 : lowLead
            let chCurrentlyPlaying: Bool
            if case .playing = channelStates[id] {
                chCurrentlyPlaying = true
            } else {
                chCurrentlyPlaying = false
            }

            let isRendering = (seekPendingTarget == nil && p.timeControlStatus == .playing)
            let hasEnoughToRelease = seekPendingTarget == nil && (nearEnd || isRendering || item.isPlaybackLikelyToKeepUp || leadSec >= chReadyLead)
            let hasEnoughToContinue = seekPendingTarget == nil && (
                nearEnd || isRendering || leadSec >= chLowLead || item.isPlaybackLikelyToKeepUp ||
                (inReleaseGrace && p.timeControlStatus == .waitingToPlayAtSpecifiedRate)
            )
            let useReleaseCheck = nonBlockingAux ? (!chCurrentlyPlaying || isBarrierBuffering) : isBarrierBuffering
            let chReady = useReleaseCheck ? hasEnoughToRelease : hasEnoughToContinue
            chReadyMap[id] = chReady

            if chReady {
                // CRITICAL: an already-ready camera holding at the barrier for siblings must NEVER time out!
                lastProgressAt[id] = now
                readyCount += 1
                progressSum += 1.0
                if isPrimary {
                    primaryReady = true
                    primaryProgress = 1.0
                }
                if isPlaying && !isBarrierBuffering {
                    nextStates[id] = .playing
                } else if !isPlaying {
                    nextStates[id] = .idle
                } else {
                    nextStates[id] = .ready
                }
            } else {
                let lastProg = lastProgressAt[id] ?? now
                if isPlaying && now.timeIntervalSince(lastProg) >= Self.stallTimeoutSec {
                    p.pause()
                    nextStates[id] = .failed("缓冲超时")
                    chReadyMap[id] = false
                    healthyCount -= 1
                    if isPrimary { primaryHealthy = false }
                    continue
                }
                let rawRatio: Double
                if leadSec > 0.01 {
                    rawRatio = min(1.0, leadSec / max(0.1, chReadyLead))
                } else if maxEndSec > 0.05 && evalTime > 0.5 {
                    rawRatio = 0.75 * min(1.0, maxEndSec / evalTime)
                } else {
                    rawRatio = 0
                }
                let pct = max(15, min(99, Int((15.0 + 84.0 * rawRatio).rounded())))
                nextStates[id] = .buffering(pct)
                progressSum += Double(pct) / 100.0
                if isPrimary { primaryProgress = Double(pct) / 100.0 }
                if !nonBlockingAux && laggingLabel == nil {
                    laggingLabel = ch.label
                }
            }
        }

        if nextStates != channelStates {
            channelStates = nextStates
        }
        setPublishedIfChanged(\.readyChannelCount, readyCount)

        let effectiveBuf = (nonBlockingAux && primaryHealthy) ? primaryTimelineBuf : (healthyCount > 0 ? minTimelineBuf : 0)
        let quantizedBuf = (effectiveBuf * 50).rounded() / 50
        setPublishedIfChanged(\.bufferedFraction, quantizedBuf)

        let rawProg = (nonBlockingAux && primaryHealthy)
            ? primaryProgress
            : (healthyCount > 0 ? min(1.0, progressSum / Double(healthyCount)) : 0)
        let quantizedProg = (rawProg * 50).rounded() / 50
        setPublishedIfChanged(\.overallLoadProgress, quantizedProg)

        if !isPlaying || isScrubbing || healthyCount == 0 {
            setPublishedIfChanged(\.isBarrierBuffering, false)
            setPublishedIfChanged(\.bufferingLabel, nil)
            for p in players.values where p.rate != 0 { p.pause() }
            return
        }

        let barrierSatisfied: Bool
        if nonBlockingAux {
            barrierSatisfied = primaryHealthy ? primaryReady : (readyCount > 0)
        } else {
            barrierSatisfied = (readyCount >= healthyCount)
        }

        if !barrierSatisfied {
            if !isBarrierBuffering {
                isBarrierBuffering = true
            }
            // CRITICAL: NEVER pause a player that is still buffering! On iOS, pausing an AVPlayer
            // halts progressive MP4 mdat prefetching and deadlocks loadedTimeRanges at 0s (15%).
            // Only hold already-ready sibling players paused at the lockstep barrier.
            for id in healthyActiveCameraIds {
                guard let p = players[id] else { continue }
                // Before .readyToPlay, wait to call play() if an initial seek is pending so we don't fetch from 0s;
                // once .readyToPlay has queued seek(to:), keep player actively downloading!
                if pendingSeekSec[id] != nil && p.currentItem?.status != .readyToPlay {
                    continue
                }
                let ready = chReadyMap[id] ?? false
                if isMultiMode && !nonBlockingAux && ready {
                    if p.rate != 0 { p.pause() }
                } else {
                    startPlayerDownloading(p)
                }
            }
            let pct = Int((quantizedProg * 100).rounded())
            let newLabel: String
            if nonBlockingAux {
                let pLabel = activeChannel?.label ?? "主画面"
                newLabel = "正在加载 \(pLabel) 原画 · \(pct)%"
            } else if isMultiMode {
                let lagSuffix = laggingLabel.map { " · \($0)" } ?? ""
                newLabel = "同步缓冲 \(readyCount)/\(healthyCount) 路 · \(pct)%\(lagSuffix)"
            } else {
                newLabel = "正在缓冲 · \(pct)%"
            }
            setPublishedIfChanged(\.bufferingLabel, newLabel)
            return
        }

        // RELEASE BARRIER
        let wasBuffering = isBarrierBuffering
        if wasBuffering {
            lastBarrierReleaseAt = now
        }
        setPublishedIfChanged(\.isBarrierBuffering, false)
        setPublishedIfChanged(\.bufferingLabel, nil)

        if nonBlockingAux {
            // Smart hybrid mode: primary IS the master clock — adopt its keyframe-snapped position on release
            // instead of seeking it backward/forward by <1 GOP (which would cancel playImmediately!).
            if wasBuffering, let pid = primaryId, let pp = players[pid], pp.currentItem?.status == .readyToPlay {
                let pSec = CMTimeGetSeconds(pp.currentTime())
                if pSec.isFinite && pSec >= 0 {
                    currentTime = pSec
                }
            }
            var playingStates = channelStates
            let syncTarget = CMTime(seconds: currentTime, preferredTimescale: 600)
            for id in healthyActiveCameraIds {
                guard let p = players[id], p.currentItem?.status == .readyToPlay, pendingSeekSec[id] == nil else { continue }
                let isPrimary = (id == primaryId)
                let ready = chReadyMap[id] ?? false
                if !ready && !isPrimary {
                    // Keep auxiliary player actively downloading (never pause-deadlock!), just don't mark .playing yet.
                    startPlayerDownloading(p)
                    continue
                }
                let secs = CMTimeGetSeconds(p.currentTime())
                if !isPrimary && (!secs.isFinite || abs(secs - currentTime) > 1.2) {
                    let rate = playbackRate
                    p.seek(
                        to: syncTarget,
                        toleranceBefore: CMTime(seconds: 0.6, preferredTimescale: 600),
                        toleranceAfter: CMTime(seconds: 0.5, preferredTimescale: 600)
                    ) { [weak self, weak p] _ in
                        Task { @MainActor in
                            guard let self, let p, self.isPlaying, !self.isBarrierBuffering else { return }
                            p.playImmediately(atRate: rate)
                        }
                    }
                } else if abs(p.rate - playbackRate) > 0.01 || p.timeControlStatus != .playing {
                    // Force immediate decode/render once our 0.5s GOP lead is satisfied instead of
                    // staying trapped in AVPlayer's conservative 45MB whole-file stall heuristic!
                    p.playImmediately(atRate: playbackRate)
                }
                playingStates[id] = .playing
            }
            if playingStates != channelStates {
                channelStates = playingStates
            }
            return
        }

        var soughtIds: Set<String> = []
        if isMultiMode && (wasBuffering || needsDriftCorrection()) {
            if wasBuffering, let mid = pickMasterCameraId(), let mp = players[mid], mp.currentItem?.status == .readyToPlay {
                let mSec = CMTimeGetSeconds(mp.currentTime())
                if mSec.isFinite && mSec >= 0 && abs(mSec - currentTime) <= 1.6 {
                    currentTime = mSec
                }
            }
            lastDriftSyncAt = now
            let syncTarget = CMTime(seconds: currentTime, preferredTimescale: 600)
            let driftThreshold = 1.2
            let rate = playbackRate
            for id in healthyActiveCameraIds {
                guard let p = players[id], p.currentItem?.status == .readyToPlay else { continue }
                let secs = CMTimeGetSeconds(p.currentTime())
                if !secs.isFinite || abs(secs - currentTime) > driftThreshold {
                    soughtIds.insert(id)
                    p.seek(
                        to: syncTarget,
                        toleranceBefore: CMTime(seconds: 0.6, preferredTimescale: 600),
                        toleranceAfter: CMTime(seconds: 0.5, preferredTimescale: 600)
                    ) { [weak self, weak p] _ in
                        Task { @MainActor in
                            guard let self, let p, self.isPlaying, !self.isBarrierBuffering else { return }
                            p.playImmediately(atRate: rate)
                        }
                    }
                }
            }
        }

        var playingStates = channelStates
        for id in healthyActiveCameraIds {
            guard let p = players[id] else { continue }
            if !soughtIds.contains(id) && (abs(p.rate - playbackRate) > 0.01 || p.timeControlStatus != .playing) {
                p.playImmediately(atRate: playbackRate)
            }
            playingStates[id] = .playing
        }
        if playingStates != channelStates {
            channelStates = playingStates
        }
    }

    private func setPublishedIfChanged<T: Equatable>(_ keyPath: ReferenceWritableKeyPath<MultiCameraPlaybackController, T>, _ value: T) {
        if self[keyPath: keyPath] != value {
            self[keyPath: keyPath] = value
        }
    }

    private func needsDriftCorrection() -> Bool {
        let now = Date()
        guard now.timeIntervalSince(lastDriftSyncAt) >= 3.0 else { return false }
        let ids = healthyActiveCameraIds
        guard ids.count > 1 else { return false }
        var minT = Double.greatestFiniteMagnitude
        var maxT = -Double.greatestFiniteMagnitude
        for id in ids {
            guard let p = players[id], p.currentItem?.status == .readyToPlay else { continue }
            let t = CMTimeGetSeconds(p.currentTime())
            guard t.isFinite else { continue }
            minT = min(minT, t)
            maxT = max(maxT, t)
        }
        return (maxT - minT) > 0.85
    }

    nonisolated static func computeBufferMetrics(
        ranges: [(start: Double, duration: Double)],
        at timeSec: Double
    ) -> (leadSec: Double, maxEndSec: Double) {
        var bestLead: Double = 0
        var maxEnd: Double = 0
        for r in ranges {
            guard r.start.isFinite, r.duration.isFinite, r.duration > 0 else { continue }
            let end = r.start + r.duration
            maxEnd = max(maxEnd, end)
            // Allow up to 1.6s leading keyframe snap / initial PTS offset so a 0.5-1.0s Tesla GOP
            // starting at the next sync keyframe is never falsely rejected as 0s (16%)!
            if timeSec >= r.start - 1.6 && timeSec <= end + 0.25 {
                let anchor = max(timeSec, r.start)
                bestLead = max(bestLead, end - anchor)
            }
        }
        return (bestLead, maxEnd)
    }

    private func bufferMetrics(for item: AVPlayerItem, at timeSec: Double) -> (leadSec: Double, maxEndSec: Double) {
        let pairs: [(start: Double, duration: Double)] = item.loadedTimeRanges.map { value in
            let range = value.timeRangeValue
            return (CMTimeGetSeconds(range.start), CMTimeGetSeconds(range.duration))
        }
        return Self.computeBufferMetrics(ranges: pairs, at: timeSec)
    }

    private func seekActivePlayers(to seconds: Double, exact: Bool) {
        let target = CMTime(seconds: seconds, preferredTimescale: 600)
        let tol: CMTime = exact ? .zero : CMTime(seconds: 0.2, preferredTimescale: 600)
        for id in activeCameraIds {
            guard let p = players[id], p.currentItem?.status == .readyToPlay else { continue }
            p.seek(to: target, toleranceBefore: tol, toleranceAfter: tol)
        }
    }

    private func pickMasterCameraId() -> String? {
        let healthy = healthyActiveCameraIds
        if let sel = activeChannel?.id, healthy.contains(sel) {
            return sel
        }
        return healthy.first ?? activeCameraIds.first
    }

    private func rebindEndObserver() {
        removeEndObserver()
        guard let mid = pickMasterCameraId(), let item = players[mid]?.currentItem else { return }
        masterCameraId = mid
        endObserver = NotificationCenter.default.addObserver(
            forName: .AVPlayerItemDidPlayToEndTime,
            object: item,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor in
                guard let self else { return }
                if self.loopPlayback {
                    self.seek(to: 0)
                    self.isPlaying = true
                    self.resetWatchdogs()
                    self.evaluateBarrierAndSync()
                    self.onClipEnded?()
                } else {
                    self.pause()
                }
            }
        }
    }

    private func removeEndObserver() {
        if let obs = endObserver {
            NotificationCenter.default.removeObserver(obs)
        }
        endObserver = nil
    }

    private func loadTelemetryIfNeeded(client: GatewayClient?) {
        guard let client else { return }
        let clipId = channels.first(where: { $0.id == "front" && $0.clipId != nil })?.clipId
            ?? activeChannel?.clipId
            ?? channels.compactMap(\.clipId).first
        guard let clipId, !clipId.isEmpty, clipId != loadedTelemetryClipId else { return }
        loadedTelemetryClipId = clipId
        telemetryTask?.cancel()
        telemetryTask = Task {
            // Yield 450ms so initial multi-camera moov HTTP Range requests finish uncontested first.
            try? await Task.sleep(nanoseconds: 450_000_000)
            guard !Task.isCancelled else { return }
            do {
                let resp = try await client.fetchClipTelemetry(clipId: clipId)
                guard !Task.isCancelled else { return }
                if let dur = resp.durationSec, dur > 0 {
                    self.duration = dur
                }
                if resp.hasTelemetry, let tl = resp.timeline, !tl.isEmpty {
                    self.timeline = tl
                    self.hasDynamicTimeline = tl.count > 1
                    self.updateTelemetryForTime(self.currentTime)
                } else if resp.hasTelemetry, let single = resp.telemetry, single.hasData {
                    self.timeline = [TimedTelemetry(t: 0, data: single)]
                    self.hasDynamicTimeline = false
                    self.currentTelemetry = single
                } else {
                    self.timeline = []
                    self.hasDynamicTimeline = false
                    self.currentTelemetry = self.fallbackTelemetry
                }
            } catch {
                self.currentTelemetry = self.fallbackTelemetry
            }
        }
    }

    private func updateTelemetryForTime(_ sec: Double) {
        guard !timeline.isEmpty else {
            currentTelemetry = fallbackTelemetry
            return
        }
        var lo = 0
        var hi = timeline.count - 1
        var best = 0
        while lo <= hi {
            let mid = (lo + hi) / 2
            if timeline[mid].t <= sec {
                best = mid
                lo = mid + 1
            } else {
                hi = mid - 1
            }
        }
        currentTelemetry = timeline[best].data
    }
}

/// Samples real-time downstream throughput on physical Wi-Fi (`en*`) and cellular (`pdp_ip*`)
/// interfaces via POSIX `getifaddrs` (excluding `utun*` so Tailscale traffic is never double-counted).
struct NetworkInterfaceSpeedSampler {
    private var prevBytesByIface: [String: UInt32] = [:]
    private var prevSampleAt: Date?

    mutating func reset() {
        prevBytesByIface.removeAll()
        prevSampleAt = nil
    }

    mutating func sampleBytesPerSec(now: Date) -> Double {
        let current = readPhysicalRxBytes()
        defer {
            prevBytesByIface = current
            prevSampleAt = now
        }
        guard let prevAt = prevSampleAt else { return 0 }
        let dt = now.timeIntervalSince(prevAt)
        guard dt > 0.1 && dt < 5.0 else { return 0 }

        var deltaBytes: UInt64 = 0
        for (name, curr) in current {
            guard let prev = prevBytesByIface[name] else { continue }
            if curr >= prev {
                deltaBytes &+= UInt64(curr - prev)
            } else {
                // 32-bit ifi_ibytes counter wraparound
                deltaBytes &+= (UInt64(UInt32.max) - UInt64(prev)) + UInt64(curr) + 1
            }
        }
        return Double(deltaBytes) / dt
    }

    private func readPhysicalRxBytes() -> [String: UInt32] {
        var result: [String: UInt32] = [:]
        var ifaddr: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&ifaddr) == 0, let first = ifaddr else { return result }
        defer { freeifaddrs(ifaddr) }

        var ptr: UnsafeMutablePointer<ifaddrs>? = first
        while let current = ptr {
            defer { ptr = current.pointee.ifa_next }
            guard let addr = current.pointee.ifa_addr,
                  addr.pointee.sa_family == UInt8(AF_LINK),
                  let data = current.pointee.ifa_data else {
                continue
            }
            let name = String(cString: current.pointee.ifa_name)
            // Count only physical NICs (Wi-Fi en* & cellular pdp_ip*) to avoid double-counting Tailscale utun*.
            guard name.hasPrefix("en") || name.hasPrefix("pdp_ip") else { continue }
            let ifData = data.assumingMemoryBound(to: if_data.self).pointee
            result[name] = ifData.ifi_ibytes
        }
        return result
    }
}
