import AVFoundation
import CoreImage
import PhotosUI
import SwiftUI
import UIKit

enum QRImageDecoder {
    static func decode(from data: Data) -> String? {
        guard let uiImage = UIImage(data: data) else { return nil }
        let ciImage: CIImage?
        if let cg = uiImage.cgImage {
            ciImage = CIImage(cgImage: cg)
        } else if let existing = uiImage.ciImage {
            ciImage = existing
        } else {
            ciImage = nil
        }
        guard let ci = ciImage else { return nil }
        let detector = CIDetector(
            ofType: CIDetectorTypeQRCode,
            context: nil,
            options: [CIDetectorAccuracy: CIDetectorAccuracyHigh]
        )
        let features = detector?.features(in: ci) as? [CIQRCodeFeature] ?? []
        return features.compactMap(\.messageString).first(where: { !$0.isEmpty })
    }
}

struct QRScannerSheet: View {
    @Environment(\.dismiss) private var dismiss
    let onScanned: (String) -> Void

    @State private var cameraError: String?
    @State private var photoItem: PhotosPickerItem?
    @State private var photoDecodeError: String?

    var body: some View {
        NavigationStack {
            ZStack {
                Color.black.ignoresSafeArea()

                if let cameraError {
                    VStack(spacing: 14) {
                        Image(systemName: "camera.fill")
                            .font(.largeTitle)
                            .foregroundStyle(.white.opacity(0.6))
                        Text(cameraError)
                            .font(.subheadline)
                            .foregroundStyle(.white)
                            .multilineTextAlignment(.center)
                            .padding(.horizontal, 28)
                    }
                } else {
                    CameraQRRepresentable(
                        onCode: { code in
                            onScanned(code)
                            dismiss()
                        },
                        onError: { msg in
                            cameraError = msg
                        }
                    )
                    .ignoresSafeArea()

                    // Minimalist Apple viewfinder overlay
                    VStack {
                        Spacer()
                        RoundedRectangle(cornerRadius: 24, style: .continuous)
                            .stroke(Color.white.opacity(0.88), lineWidth: 2.5)
                            .frame(width: 240, height: 240)
                        Text("将管理后台的一次性配对二维码放入框内")
                            .font(.footnote.weight(.medium))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 8)
                            .background(Color.black.opacity(0.55))
                            .clipShape(Capsule())
                            .padding(.top, 20)
                        Spacer()
                    }
                }

                // Bottom album picker bar
                VStack(spacing: 10) {
                    Spacer()
                    if let photoDecodeError {
                        Text(photoDecodeError)
                            .font(.footnote.weight(.medium))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 8)
                            .background(Color.red.opacity(0.82))
                            .clipShape(Capsule())
                    }

                    PhotosPicker(selection: $photoItem, matching: .images) {
                        Label("从相册选择二维码图片", systemImage: "photo.on.rectangle")
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 20)
                            .padding(.vertical, 12)
                            .background(.ultraThinMaterial)
                            .background(Color.black.opacity(0.45))
                            .clipShape(Capsule())
                    }
                    .padding(.bottom, 28)
                }
            }
            .navigationTitle("扫码绑定")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("关闭") { dismiss() }
                        .foregroundStyle(.white)
                }
            }
            .onChange(of: photoItem) { _, newItem in
                guard let newItem else { return }
                Task {
                    photoDecodeError = nil
                    if let data = try? await newItem.loadTransferable(type: Data.self),
                       let decoded = QRImageDecoder.decode(from: data) {
                        let gen = UINotificationFeedbackGenerator()
                        gen.notificationOccurred(.success)
                        onScanned(decoded)
                        dismiss()
                    } else {
                        photoDecodeError = "未在所选图片中识别到二维码，请换一张清晰的截图"
                    }
                    photoItem = nil
                }
            }
        }
    }
}

private struct CameraQRRepresentable: UIViewControllerRepresentable {
    let onCode: (String) -> Void
    let onError: (String) -> Void

    func makeUIViewController(context: Context) -> QRScannerController {
        let vc = QRScannerController()
        vc.onCode = onCode
        vc.onError = onError
        return vc
    }

    func updateUIViewController(_ uiViewController: QRScannerController, context: Context) {}
}

private final class QRScannerController: UIViewController, AVCaptureMetadataOutputObjectsDelegate {
    var onCode: ((String) -> Void)?
    var onError: ((String) -> Void)?

    private let session = AVCaptureSession()
    private var previewLayer: AVCaptureVideoPreviewLayer?
    private var didEmit = false

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .black

        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized:
            setupCapture()
        case .notDetermined:
            AVCaptureDevice.requestAccess(for: .video) { [weak self] granted in
                DispatchQueue.main.async {
                    if granted {
                        self?.setupCapture()
                    } else {
                        self?.onError?("未开启相机权限，可点击下方从相册选择二维码图片。")
                    }
                }
            }
        default:
            onError?("未开启相机权限，可点击下方从相册选择二维码图片。")
        }
    }

    override func viewDidLayoutSubviews() {
        super.viewDidLayoutSubviews()
        previewLayer?.frame = view.bounds
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        if session.isRunning {
            DispatchQueue.global(qos: .userInitiated).async { [session] in
                session.stopRunning()
            }
        }
    }

    private func setupCapture() {
        guard let device = AVCaptureDevice.default(for: .video),
              let input = try? AVCaptureDeviceInput(device: device),
              session.canAddInput(input) else {
            onError?("当前设备无可用摄像头，可点击下方从相册选择二维码图片。")
            return
        }
        session.addInput(input)

        let output = AVCaptureMetadataOutput()
        guard session.canAddOutput(output) else {
            onError?("无法初始化二维码识别器。")
            return
        }
        session.addOutput(output)
        output.setMetadataObjectsDelegate(self, queue: DispatchQueue.main)
        output.metadataObjectTypes = [.qr]

        let layer = AVCaptureVideoPreviewLayer(session: session)
        layer.videoGravity = .resizeAspectFill
        layer.frame = view.bounds
        view.layer.addSublayer(layer)
        previewLayer = layer

        DispatchQueue.global(qos: .userInitiated).async { [session] in
            session.startRunning()
        }
    }

    func metadataOutput(
        _ output: AVCaptureMetadataOutput,
        didOutput metadataObjects: [AVMetadataObject],
        from connection: AVCaptureConnection
    ) {
        guard !didEmit,
              let obj = metadataObjects.first as? AVMetadataMachineReadableCodeObject,
              let str = obj.stringValue, !str.isEmpty else {
            return
        }
        didEmit = true
        session.stopRunning()
        let gen = UINotificationFeedbackGenerator()
        gen.notificationOccurred(.success)
        onCode?(str)
    }
}
