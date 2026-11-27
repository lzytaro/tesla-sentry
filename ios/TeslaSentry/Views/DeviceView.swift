import SwiftUI

struct DeviceView: View {
    @EnvironmentObject private var store: GatewayStore
    @State private var showRepairSheet = false
    @State private var showUnpairConfirm = false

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
                    LabeledContent("设备名称", value: store.device?.displayName ?? "F50 网关")
                    LabeledContent("远程地址", value: store.pairedConfig?.tailnetAddress ?? "--")
                    LabeledContent("软件版本", value: store.device.map { "v\($0.version)" } ?? "--")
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
                                    Text("可用空间")
                                    Spacer()
                                    Text(ByteCountFormatter.string(fromByteCount: Int64(st.freeBytes), countStyle: .file))
                                        .foregroundStyle(.secondary)
                                }
                                ProgressView(value: min(1.0, st.usedPercent / 100.0))
                                    .tint(st.spaceWarning ? .orange : .blue)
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
        }
    }
}
