import PhotosUI
import SwiftUI
import UIKit

struct PairingView: View {
    @EnvironmentObject private var store: GatewayStore
    @Environment(\.dismiss) private var dismiss

    var isModal: Bool = false

    // Empty by default on first install; user selects from LAN scan, scans QR, or enters manually.
    @State private var gatewayAddress: String = ""
    @State private var pairingCode: String = ""
    @State private var qrPayloadInput: String = ""
    @State private var showScanner: Bool = false
    @State private var albumPhotoItem: PhotosPickerItem?
    @State private var isSubmitting: Bool = false
    @State private var errorMessage: String?
    @State private var selectedHint: String?

    @StateObject private var lanScanner = LANDiscoveryService()

    private var canSubmit: Bool {
        !isSubmitting &&
        !gatewayAddress.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty &&
        !pairingCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    HStack(spacing: 14) {
                        ShaoyingMarkView(size: 46)
                        VStack(alignment: .leading, spacing: 4) {
                            Text("哨影 · 绑定车内网关")
                                .font(.title3.bold())
                            Text("支持局域网自动发现设备、扫码、相册选图，或在管理后台一键跳转配对。")
                                .font(.footnote)
                                .foregroundStyle(.secondary)
                        }
                    }
                    .padding(.vertical, 4)

                    Button {
                        showScanner = true
                    } label: {
                        Label("扫描管理后台二维码", systemImage: "qrcode.viewfinder")
                            .font(.body.weight(.semibold))
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, 4)
                    }

                    PhotosPicker(selection: $albumPhotoItem, matching: .images) {
                        Label("从相册选择二维码图片", systemImage: "photo.on.rectangle")
                            .font(.body.weight(.medium))
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, 4)
                    }
                }

                // LAN Device Discovery Section
                Section {
                    HStack {
                        Label(lanScanner.isScanning ? "正在扫描局域网设备..." : "扫描局域网内的哨影网关", systemImage: "wifi")
                            .font(.subheadline.weight(.medium))
                        Spacer()
                        if lanScanner.isScanning {
                            ProgressView()
                        } else {
                            Button("重新扫描") {
                                lanScanner.startScan()
                            }
                            .font(.subheadline)
                        }
                    }

                    if lanScanner.devices.isEmpty && !lanScanner.isScanning && !lanScanner.statusText.isEmpty {
                        Text(lanScanner.statusText)
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                    }

                    ForEach(lanScanner.devices) { dev in
                        Button {
                            gatewayAddress = dev.baseURL
                            selectedHint = "已选中「\(dev.displayName)」，请输入 8 位配对码完成绑定"
                        } label: {
                            HStack(spacing: 12) {
                                ShaoyingMarkView(size: 32)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(dev.vehicleName.isEmpty ? dev.displayName : "\(dev.displayName) · \(dev.vehicleName)")
                                        .font(.subheadline.weight(.semibold))
                                        .foregroundStyle(.primary)
                                    Text(dev.baseURL)
                                        .font(.caption)
                                        .monospacedDigit()
                                        .foregroundStyle(.secondary)
                                }
                                Spacer()
                                if gatewayAddress == dev.baseURL {
                                    Image(systemName: "checkmark.circle.fill")
                                        .foregroundStyle(.blue)
                                } else {
                                    Text("选择")
                                        .font(.caption.weight(.medium))
                                        .foregroundStyle(.blue)
                                }
                            }
                            .padding(.vertical, 2)
                        }
                        .buttonStyle(.plain)
                    }
                } header: {
                    Text("局域网发现")
                }

                Section("网关地址与一次性配对码") {
                    TextField("网关地址（如 http://192.168.8.1:8080）", text: $gatewayAddress)
                        .keyboardType(.URL)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                    TextField("8 位配对码（如 8492-3107）", text: $pairingCode)
                        .keyboardType(.asciiCapable)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                    if let selectedHint {
                        Text(selectedHint)
                            .font(.footnote)
                            .foregroundStyle(.blue)
                    }
                }

                Section("或粘贴配对二维码内容") {
                    TextField("粘贴 JSON 二维码内容自动填充", text: $qrPayloadInput)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .onChange(of: qrPayloadInput) { _, newValue in
                            parseQRPayload(newValue)
                        }
                }

                if let errorMessage {
                    Section {
                        Text(errorMessage)
                            .font(.footnote)
                            .foregroundStyle(.red)
                    }
                }

                Section {
                    Button {
                        Task { await submitPairing() }
                    } label: {
                        HStack {
                            Spacer()
                            if isSubmitting {
                                ProgressView()
                            } else {
                                Text("完成配对")
                                    .fontWeight(.semibold)
                            }
                            Spacer()
                        }
                    }
                    .disabled(!canSubmit)
                }
            }
            .navigationTitle("绑定网关")
            .toolbar {
                if isModal {
                    ToolbarItem(placement: .topBarTrailing) {
                        Button("取消") { dismiss() }
                    }
                }
            }
            .onAppear {
                lanScanner.startScan()
            }
            .onDisappear {
                lanScanner.stopScan()
            }
            .sheet(isPresented: $showScanner) {
                QRScannerSheet { scanned in
                    handleDecodedQR(scanned)
                }
            }
            .onChange(of: albumPhotoItem) { _, newItem in
                guard let newItem else { return }
                Task {
                    errorMessage = nil
                    if let data = try? await newItem.loadTransferable(type: Data.self),
                       let decoded = QRImageDecoder.decode(from: data) {
                        handleDecodedQR(decoded)
                    } else {
                        errorMessage = "未在所选图片中识别到有效二维码，请重新选择"
                    }
                    albumPhotoItem = nil
                }
            }
        }
    }

    private func handleDecodedQR(_ raw: String) {
        qrPayloadInput = raw
        parseQRPayload(raw)
        if canSubmit {
            Task { await submitPairing() }
        }
    }

    private func parseQRPayload(_ raw: String) {
        if let url = URL(string: raw), let link = PairingDeepLink.parse(url) {
            gatewayAddress = link.baseURL
            pairingCode = link.code
            return
        }
        guard let data = raw.data(using: .utf8),
              let payload = try? JSONDecoder().decode(PairingQRPayload.self, from: data) else {
            return
        }
        pairingCode = payload.code
        if let url = payload.preferredBaseURL {
            gatewayAddress = url
        }
    }

    private func submitPairing() async {
        isSubmitting = true
        errorMessage = nil
        defer { isSubmitting = false }
        do {
            try await store.pair(
                baseURL: gatewayAddress,
                code: pairingCode,
                deviceName: UIDevice.current.name
            )
            if isModal { dismiss() }
        } catch {
            errorMessage = error.localizedDescription
        }
    }
}
