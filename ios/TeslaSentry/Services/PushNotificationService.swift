import Foundation
import Security
import UIKit
import UserNotifications

enum PushCredentialVault {
    private static let service = "com.lzytaro.teslasentry.push"
    private static let account = "relay-credential-v1"

    static func save(_ cred: PushRelayCredential) {
        guard let data = try? JSONEncoder().encode(cred) else { return }
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
        var add = query
        add[kSecValueData as String] = data
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
        SecItemAdd(add as CFDictionary, nil)
    }

    static func load() -> PushRelayCredential? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var result: AnyObject?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data else {
            return nil
        }
        return try? JSONDecoder().decode(PushRelayCredential.self, from: data)
    }

    static func clear() {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
    }
}

@MainActor
final class PushNotificationManager: ObservableObject {
    static let shared = PushNotificationManager()

    private static let relayURLDefaultsKey = "shaoying.push.relayURL"
    private static let relayClientKeyDefaultsKey = "shaoying.push.relayClientKey"

    @Published var authorizationStatus: UNAuthorizationStatus = .notDetermined
    @Published var apnsDeviceTokenHex: String?
    @Published var relayCredential: PushRelayCredential?
    @Published var relayURL: String
    @Published var relayClientKey: String
    @Published var isBusy: Bool = false
    @Published var statusMessage: String?
    @Published var lastError: String?

    var onOpenEvent: ((String) -> Void)?
    var onCredentialUpdated: ((PushRelayCredential) async -> Void)?

    private var pendingEventIdBeforeHandler: String?

    private init() {
        let bundledURL = (Bundle.main.object(forInfoDictionaryKey: "ShaoyingPushRelayURL") as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let bundledKey = (Bundle.main.object(forInfoDictionaryKey: "ShaoyingPushRelayClientKey") as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""

        let savedURL = UserDefaults.standard.string(forKey: Self.relayURLDefaultsKey)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let savedKey = UserDefaults.standard.string(forKey: Self.relayClientKeyDefaultsKey)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""

        self.relayURL = savedURL.isEmpty ? bundledURL : savedURL
        self.relayClientKey = savedKey.isEmpty ? bundledKey : savedKey
        self.relayCredential = PushCredentialVault.load()

        Task {
            await refreshAuthorizationStatus()
        }
    }

    var apnsEnvironment: String {
        #if DEBUG
        return "sandbox"
        #else
        return "production"
        #endif
    }

    var isAuthorized: Bool {
        authorizationStatus == .authorized || authorizationStatus == .provisional || authorizationStatus == .ephemeral
    }

    var normalizedRelayURL: String {
        let trimmed = relayURL.trimmingCharacters(in: .whitespacesAndNewlines)
            .trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        guard !trimmed.isEmpty else { return "" }
        if trimmed.hasPrefix("http://") || trimmed.hasPrefix("https://") {
            return trimmed
        }
        return "https://\(trimmed)"
    }

    func saveRelaySettings(url: String, clientKey: String) {
        self.relayURL = url.trimmingCharacters(in: .whitespacesAndNewlines)
        self.relayClientKey = clientKey.trimmingCharacters(in: .whitespacesAndNewlines)
        UserDefaults.standard.set(self.relayURL, forKey: Self.relayURLDefaultsKey)
        UserDefaults.standard.set(self.relayClientKey, forKey: Self.relayClientKeyDefaultsKey)
    }

    func flushPendingEventIfNeeded() {
        guard let eventId = pendingEventIdBeforeHandler, let handler = onOpenEvent else { return }
        pendingEventIdBeforeHandler = nil
        handler(eventId)
    }

    func refreshAuthorizationStatus() async {
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        self.authorizationStatus = settings.authorizationStatus
        if isAuthorized && apnsDeviceTokenHex == nil {
            UIApplication.shared.registerForRemoteNotifications()
        }
    }

    func requestAuthorizationAndRegister() async {
        lastError = nil
        statusMessage = nil
        do {
            let granted = try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge])
            await refreshAuthorizationStatus()
            if granted {
                UIApplication.shared.registerForRemoteNotifications()
                statusMessage = "已授权通知，正在向推送中继注册设备..."
                if apnsDeviceTokenHex != nil {
                    _ = await registerWithRelayIfPossible()
                }
            } else {
                lastError = "未授予通知权限，请在系统设置中为「哨影」开启通知"
            }
        } catch {
            lastError = "请求通知权限失败：\(error.localizedDescription)"
        }
    }

    func didRegisterForRemoteNotifications(deviceToken: Data) {
        let hex = deviceToken.map { String(format: "%02x", $0) }.joined()
        self.apnsDeviceTokenHex = hex
        self.lastError = nil
        Task {
            _ = await registerWithRelayIfPossible()
        }
    }

    func didFailToRegisterForRemoteNotifications(error: Error) {
        self.lastError = "APNs 设备注册失败：\(error.localizedDescription)"
    }

    @discardableResult
    func registerWithRelayIfPossible() async -> PushRelayCredential? {
        let endpoint = normalizedRelayURL
        guard !endpoint.isEmpty else {
            statusMessage = "请先填写推送中继服务地址"
            return nil
        }
        guard let deviceToken = apnsDeviceTokenHex, !deviceToken.isEmpty else {
            if isAuthorized {
                UIApplication.shared.registerForRemoteNotifications()
                statusMessage = "等待系统返回 APNs 设备令牌（模拟器不支持 APNs）"
            }
            return relayCredential
        }
        guard let url = URL(string: "\(endpoint)/v1/devices/register") else {
            lastError = "推送中继地址格式无效"
            return nil
        }

        isBusy = true
        defer { isBusy = false }
        lastError = nil

        struct ReqBody: Encodable {
            let device_token: String
            let env: String
        }

        var req = URLRequest(url: url, timeoutInterval: 10)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if !relayClientKey.isEmpty {
            req.setValue(relayClientKey, forHTTPHeaderField: "X-App-Client-Key")
        }

        do {
            req.httpBody = try JSONEncoder().encode(ReqBody(device_token: deviceToken, env: apnsEnvironment))
            let (data, response) = try await URLSession.shared.data(for: req)
            guard let http = response as? HTTPURLResponse else {
                lastError = "推送中继无响应"
                return nil
            }
            guard (200..<300).contains(http.statusCode) else {
                if let env = try? JSONDecoder().decode(APIErrorEnvelope.self, from: data) {
                    lastError = "中继注册失败：\(env.error.message)"
                } else {
                    lastError = "中继注册失败（HTTP \(http.statusCode)）"
                }
                return nil
            }
            let decoded = try JSONDecoder().decode(PushRelayRegisterResponse.self, from: data)
            let cred = PushRelayCredential(
                tokenId: decoded.tokenId,
                pushToken: decoded.pushToken,
                revokeSecret: decoded.revokeSecret,
                relayURL: endpoint,
                env: decoded.env,
                registeredAt: Date()
            )
            PushCredentialVault.save(cred)
            self.relayCredential = cred
            self.statusMessage = "已获取推送令牌，正在同步到 F50 网关..."
            if let callback = onCredentialUpdated {
                await callback(cred)
            }
            return cred
        } catch {
            lastError = "连接推送中继失败：\(error.localizedDescription)"
            return nil
        }
    }

    func revokeAndRotate() async {
        isBusy = true
        defer { isBusy = false }
        lastError = nil
        statusMessage = nil

        if let existing = relayCredential,
           let url = URL(string: "\(existing.relayURL)/v1/devices/revoke") {
            struct RevokeBody: Encodable {
                let push_token: String
                let revoke_secret: String
            }
            var req = URLRequest(url: url, timeoutInterval: 10)
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONEncoder().encode(
                RevokeBody(push_token: existing.pushToken, revoke_secret: existing.revokeSecret)
            )
            _ = try? await URLSession.shared.data(for: req)
        }

        PushCredentialVault.clear()
        relayCredential = nil

        if apnsDeviceTokenHex != nil {
            let newCred = await registerWithRelayIfPossible()
            if newCred != nil {
                statusMessage = "旧令牌已作废，已签发新令牌并同步到网关"
            }
        } else {
            statusMessage = "旧推送令牌已作废"
            if isAuthorized {
                UIApplication.shared.registerForRemoteNotifications()
            }
        }
    }

    func handleNotificationUserInfo(_ userInfo: [AnyHashable: Any]) {
        if let isTest = userInfo["is_test"] as? Bool, isTest {
            return
        }
        guard let eventId = userInfo["event_id"] as? String, !eventId.isEmpty else {
            return
        }
        if let handler = onOpenEvent {
            handler(eventId)
        } else {
            pendingEventIdBeforeHandler = eventId
        }
    }
}

final class AppDelegate: NSObject, UIApplicationDelegate, UNUserNotificationCenterDelegate {
    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
    ) -> Bool {
        UNUserNotificationCenter.current().delegate = self
        return true
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data) {
        Task { @MainActor in
            PushNotificationManager.shared.didRegisterForRemoteNotifications(deviceToken: deviceToken)
        }
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        Task { @MainActor in
            PushNotificationManager.shared.didFailToRegisterForRemoteNotifications(error: error)
        }
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        willPresent notification: UNNotification
    ) async -> UNNotificationPresentationOptions {
        return [.banner, .sound, .list]
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse
    ) async {
        let userInfo = response.notification.request.content.userInfo
        await MainActor.run {
            PushNotificationManager.shared.handleNotificationUserInfo(userInfo)
        }
    }
}
