import SwiftUI
import UIKit

@main
struct TeslaSentryApp: App {
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @StateObject private var store = GatewayStore()
    @StateObject private var pushManager = PushNotificationManager.shared

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(store)
                .environmentObject(pushManager)
                .onOpenURL { url in
                    Task {
                        await store.handleIncomingURL(url, deviceName: UIDevice.current.name)
                    }
                }
                .task {
                    pushManager.onOpenEvent = { eventId in
                        store.openEvent(id: eventId)
                    }
                    pushManager.onCredentialUpdated = { _ in
                        await store.syncPushSubscriptionIfNeeded(force: true)
                    }
                    pushManager.flushPendingEventIfNeeded()
                }
        }
    }
}

struct RootView: View {
    @EnvironmentObject private var store: GatewayStore
    @Environment(\.scenePhase) private var scenePhase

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
                    .task(id: "\(store.pairedConfig?.baseURL ?? "")|\(scenePhase == .active)") {
                        guard scenePhase == .active, store.pairedConfig != nil else { return }
                        await store.runNetworkMonitorLoop()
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
