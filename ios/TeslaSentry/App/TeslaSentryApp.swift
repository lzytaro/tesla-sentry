import SwiftUI
import UIKit

@main
struct TeslaSentryApp: App {
    @StateObject private var store = GatewayStore()

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(store)
                .onOpenURL { url in
                    Task {
                        await store.handleIncomingURL(url, deviceName: UIDevice.current.name)
                    }
                }
        }
    }
}

struct RootView: View {
    @EnvironmentObject private var store: GatewayStore

    var body: some View {
        ZStack(alignment: .top) {
            Group {
                if store.pairedConfig == nil {
                    PairingView()
                } else {
                    TabView(selection: $store.selectedTab) {
                        OverviewView()
                            .tabItem { Label("概览", systemImage: "rectangle.grid.2x2") }
                            .tag(RootTab.overview)

                        EventsView()
                            .tabItem { Label("事件", systemImage: "clock") }
                            .tag(RootTab.events)

                        LiveView()
                            .tabItem { Label("实时", systemImage: "play.circle") }
                            .tag(RootTab.live)

                        DeviceView()
                            .tabItem { Label("设备", systemImage: "gearshape") }
                            .tag(RootTab.device)
                    }
                    .task {
                        await store.refreshAll()
                    }
                }
            }

            if let banner = store.deepLinkBanner {
                Text(banner)
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(.white)
                    .padding(.horizontal, 16)
                    .padding(.vertical, 10)
                    .background(Color.black.opacity(0.84))
                    .clipShape(Capsule())
                    .padding(.top, 10)
                    .transition(.move(edge: .top).combined(with: .opacity))
            }
        }
        .animation(.easeInOut(duration: 0.2), value: store.deepLinkBanner)
    }
}
