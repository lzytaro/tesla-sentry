import AVFoundation
import SwiftUI
import UIKit

/// Pure AVPlayerLayer wrapper (no AVPlayerViewController / no _UIPhysicalButtonInteraction).
/// Safe for 4-way / 6-way simultaneous camera grids inside TabView and ScrollView without crashing.
private struct AVPlayerLayerRepresentable: UIViewRepresentable {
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

private final class PlayerContainerView: UIView {
    override static var layerClass: AnyClass { AVPlayerLayer.self }

    var playerLayer: AVPlayerLayer {
        // Safe because layerClass is AVPlayerLayer.self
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

struct CameraTileView: View {
    let label: String
    let streamURL: URL?
    let badgeText: String?
    let showLiveDot: Bool

    @State private var player: AVPlayer?
    @State private var loadedURL: URL?
    @State private var endObserver: NSObjectProtocol?

    var body: some View {
        ZStack {
            Color(red: 0.14, green: 0.15, blue: 0.17)

            if let player {
                AVPlayerLayerRepresentable(player: player, videoGravity: .resizeAspectFill)
            } else {
                VStack(spacing: 6) {
                    Image(systemName: "video.fill")
                        .font(.system(size: 18))
                        .foregroundStyle(.white.opacity(0.32))
                }
            }

            VStack {
                HStack {
                    Spacer()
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
        .aspectRatio(16.0 / 10.0, contentMode: .fit)
        .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        .onAppear { attachAndPlay() }
        .onChange(of: streamURL) { _, _ in attachAndPlay() }
        .onDisappear { teardownPlayer() }
    }

    private func attachAndPlay() {
        guard let url = streamURL else {
            teardownPlayer()
            return
        }
        if loadedURL == url, let existing = player {
            existing.play()
            return
        }
        teardownPlayer()
        let item = AVPlayerItem(url: url)
        let p = AVPlayer(playerItem: item)
        p.isMuted = true
        p.actionAtItemEnd = .none
        endObserver = NotificationCenter.default.addObserver(
            forName: .AVPlayerItemDidPlayToEndTime,
            object: item,
            queue: .main
        ) { _ in
            p.seek(to: .zero)
            p.play()
        }
        p.play()
        loadedURL = url
        player = p
    }

    private func teardownPlayer() {
        if let obs = endObserver {
            NotificationCenter.default.removeObserver(obs)
            endObserver = nil
        }
        player?.pause()
        player?.replaceCurrentItem(with: nil)
        player = nil
        loadedURL = nil
    }
}
