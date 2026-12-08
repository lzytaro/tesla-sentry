import SwiftUI

struct DeviceView: View {
    @EnvironmentObject private var store: GatewayStore
    @EnvironmentObject private var pushManager: PushNotificationManager
    @State private var showRepairSheet = false
    @State private var showUnpairConfirm = false
    @State private var showRotateConfirm = false
    @State private var relayURLDraft = ""
    @State private var relayKeyDraft = ""
    @State private var pushFeedback: String?
    @State private var isSendingTest = false

    private var gatewaySubscribedCount: Int {
        store.pushStatus?.activeCount ?? 0
    }

    var body: some View {
        NavigationStack {
            List {
                Section("网关状态") {
                    LabeledContent("在线状态") {
                        HStack(spacing: 6) {
                            Circle()
                                .fill(store.isOnline ? Color.green : Color.red)
                                .frame(width: 8, height: 8)
                            Text(store.isOnline ? "在线" : "离线")
                        }
                    }
                    if let err = store.errorMessage, !store.isOnline {
                        Text(err)
                            .font(.footnote)
                            .foregroundStyle(.red)
                    }
                    LabeledContent("设备名称", value: store.device?.displayName ?? "F50 网关")
                    LabeledContent("远程地址", value: store.pairedConfig?.tailnetAddress ?? "--")
                    LabeledContent("实时网络") {
                        NetworkStatsPillView(
                            speedText: store.networkSpeedText,
                            speedBytesPerSec: store.networkSpeedBytesPerSec,
                            latencyMs: store.networkLatencyMs
                        )
                    }
                    LabeledContent("软件版本", value: store.device.map { "v\($0.version)" } ?? "--")
                }

                Section {
                    LabeledContent("系统通知权限") {
                        Text(pushManager.isAuthorized ? "已开启" : "未开启")
                            .foregroundStyle(pushManager.isAuthorized ? .green : .orange)
                    }
                    LabeledContent("网关推送状态") {
                        if let st = store.pushStatus {
                            Text(st.enabled ? "已开启（\(st.activeCount) 台订阅）" : "网关端已暂停")
                                .foregroundStyle(st.enabled && st.activeCount > 0 ? .green : .secondary)
                        } else {
                            Text("未同步")
                                .foregroundStyle(.secondary)
                        }
                    }
                    if let cred = pushManager.relayCredential {
                        LabeledContent("令牌状态", value: "已签发（\(cred.env == "sandbox" ? "开发" : "正式")）")
                    }

                    TextField("推送中继地址（如 https://push.example.com）", text: $relayURLDraft)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .keyboardType(.URL)

                    SecureField("中继客户端密钥（可选）", text: $relayKeyDraft)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()

                    Button {
                        Task {
                            pushFeedback = nil
                            pushManager.saveRelaySettings(url: relayURLDraft, clientKey: relayKeyDraft)
                            if !pushManager.isAuthorized {
                                await pushManager.requestAuthorizationAndRegister()
                            } else {
                                _ = await pushManager.registerWithRelayIfPossible()
                                await store.syncPushSubscriptionIfNeeded(force: true)
                            }
                        }
                    } label: {
                        HStack {
                            Text(pushManager.isAuthorized ? "保存并同步哨兵推送" : "开启通知并注册推送")
                            Spacer()
                            if pushManager.isBusy {
                                ProgressView()
                            }
                        }
                    }
                    .disabled(pushManager.isBusy)

                    Button {
                        Task {
                            isSendingTest = true
                            pushFeedback = nil
                            defer { isSendingTest = false }
                            do {
                                let sent = try await store.sendTestPush()
                                pushFeedback = "测试推送已发出（\(sent) 台设备）"
                            } catch {
                                pushFeedback = "测试推送失败：\(error.localizedDescription)"
                            }
                        }
                    } label: {
                        HStack {
                            Text("发送测试通知")
                            Spacer()
                            if isSendingTest {
                                ProgressView()
                            }
                        }
                    }
                    .disabled(isSendingTest || gatewaySubscribedCount == 0)

                    if pushManager.relayCredential != nil {
                        Button("重置推送令牌", role: .destructive) {
                            showRotateConfirm = true
                        }
                        .disabled(pushManager.isBusy)
                    }

                    if let msg = pushFeedback ?? pushManager.statusMessage {
                        Text(msg)
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                    }
                    if let err = pushManager.lastError {
                        Text(err)
                            .font(.footnote)
                            .foregroundStyle(.red)
                    }
                } header: {
                    Text("哨兵推送通知")
                } footer: {
                    Text("网关仅向您的推送中继发送事件摘要（时间/摄像头/原因）和不透明推送令牌，不持有 Apple 密钥，视频始终仅在您的设备与 F50 之间传输。")
                }

                if let st = store.storage {
                    Section("存储与索引") {
                        LabeledContent("存储状态", value: st.connected && st.readable ? "正常" : (st.lastError ?? "异常"))
                        LabeledContent("已索引事件", value: "\(st.indexedEvents)")
                        LabeledContent("已索引片段", value: "\(st.indexedClips)")
                        LabeledContent("识别摄像头", value: "\(st.cameras.count) 路")
                        if st.totalBytes > 0 {
                            VStack(alignment: .leading, spacing: 6) {
                                HStack {
                                    Text("已用空间")
                                    Spacer()
                                    Text("\(ByteCountFormatter.string(fromByteCount: Int64(st.usedBytes), countStyle: .file)) / \(ByteCountFormatter.string(fromByteCount: Int64(st.totalBytes), countStyle: .file))")
                                        .foregroundStyle(.secondary)
                                }
                                ProgressView(value: min(1.0, st.usedPercent / 100.0))
                                    .tint(st.spaceWarning ? .orange : .blue)
                                HStack {
                                    Text("已用 \(Int(round(st.usedPercent)))%")
                                    Spacer()
                                    Text("可用 \(ByteCountFormatter.string(fromByteCount: Int64(st.freeBytes), countStyle: .file))")
                                }
                                .font(.caption)
                                .foregroundStyle(.secondary)
                            }
                            .padding(.vertical, 4)
                        }
                    }
                }

                Section("配对管理") {
                    Button("重新配对设备") {
                        showRepairSheet = true
                    }
                    Button("移除已绑定设备", role: .destructive) {
                        showUnpairConfirm = true
                    }
                }
            }
            .navigationTitle("设备")
            .refreshable {
                await store.refreshAll()
            }
            .sheet(isPresented: $showRepairSheet) {
                PairingView(isModal: true)
            }
            .confirmationDialog("确定移除此网关？", isPresented: $showUnpairConfirm, titleVisibility: .visible) {
                Button("移除设备", role: .destructive) {
                    store.unpair()
                }
                Button("取消", role: .cancel) {}
            } message: {
                Text("移除后需要重新扫描 F50 本地后台的一次性配对码才能访问。")
            }
            .confirmationDialog("重置推送令牌？", isPresented: $showRotateConfirm, titleVisibility: .visible) {
                Button("吊销旧令牌并重新签发", role: .destructive) {
                    Task {
                        await pushManager.revokeAndRotate()
                    }
                }
                Button("取消", role: .cancel) {}
            } message: {
                Text("旧推送令牌将立即在中继端失效，并自动为本机签发新令牌同步到 F50 网关。")
            }
            .onAppear {
                if relayURLDraft.isEmpty {
                    relayURLDraft = pushManager.relayURL
                }
                if relayKeyDraft.isEmpty {
                    relayKeyDraft = pushManager.relayClientKey
                }
                Task {
                    await pushManager.refreshAuthorizationStatus()
                }
            }
        }
    }
}
