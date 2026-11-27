import Darwin
import Foundation

struct DiscoveredGateway: Identifiable, Hashable {
    var id: String { deviceId.isEmpty ? "\(host):\(port)" : deviceId }
    let deviceId: String
    let displayName: String
    let vehicleName: String
    let host: String
    let port: Int
    let tailnetIP: String?
    let source: String // "udp" | "lan"

    var baseURL: String {
        "http://\(host):\(port)"
    }
}

private struct DiscoveryPayload: Decodable {
    let service: String?
    let deviceId: String?
    let displayName: String?
    let vehicleName: String?
    let port: Int?
    let tailnetIP: String?

    enum CodingKeys: String, CodingKey {
        case service
        case deviceId = "device_id"
        case displayName = "display_name"
        case vehicleName = "vehicle_name"
        case port
        case tailnetIP = "tailnet_ip"
    }
}

@MainActor
final class LANDiscoveryService: ObservableObject {
    @Published var devices: [DiscoveredGateway] = []
    @Published var isScanning: Bool = false
    @Published var statusText: String = ""

    private var scanTask: Task<Void, Never>?

    func startScan() {
        scanTask?.cancel()
        devices = []
        isScanning = true
        statusText = "正在扫描局域网内的哨影网关..."

        scanTask = Task {
            await runDiscovery()
        }
    }

    func stopScan() {
        scanTask?.cancel()
        scanTask = nil
        isScanning = false
    }

    private func upsert(_ gw: DiscoveredGateway) {
        if let idx = devices.firstIndex(where: { $0.id == gw.id || ($0.host == gw.host && $0.port == gw.port) }) {
            devices[idx] = gw
        } else {
            devices.append(gw)
        }
    }

    private func runDiscovery() async {
        defer {
            isScanning = false
            if devices.isEmpty {
                statusText = "未发现局域网设备，请确认手机与网关在同一 Wi-Fi 下"
            } else {
                statusText = "已发现 \(devices.count) 台设备，点击即可填入地址"
            }
        }

        let wifiInfo = Self.localWiFiIPv4()
        let broadcastTargets = Self.broadcastAddresses(for: wifiInfo)

        // Phase 1: Fast UDP broadcast discovery (~900ms, returns immediately on reply)
        let udpFound = await Task.detached(priority: .userInitiated) {
            Self.probeUDP(broadcastTargets: broadcastTargets, udpPort: 48620, timeoutMs: 950)
        }.value
        if Task.isCancelled { return }
        for gw in udpFound {
            upsert(gw)
        }

        // Phase 2: Fast concurrent HTTP /api/v1/health subnet scan fallback
        // (works even on routers / hotspots with UDP broadcast isolation)
        let candidates = Self.candidateIPs(wifi: wifiInfo)
        guard !candidates.isEmpty else { return }

        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 0.75
        config.timeoutIntervalForResource = 1.0
        let session = URLSession(configuration: config)
        defer { session.invalidateAndCancel() }

        let maxConcurrent = 32
        var index = 0
        await withTaskGroup(of: DiscoveredGateway?.self) { group in
            while index < min(maxConcurrent, candidates.count) {
                let ip = candidates[index]
                index += 1
                group.addTask {
                    await Self.probeHealth(session: session, ip: ip, port: 8080)
                }
            }

            while let result = await group.next() {
                if Task.isCancelled { break }
                if let gw = result {
                    upsert(gw)
                }
                if index < candidates.count {
                    let ip = candidates[index]
                    index += 1
                    group.addTask {
                        await Self.probeHealth(session: session, ip: ip, port: 8080)
                    }
                }
            }
        }
    }

    private nonisolated static func probeHealth(session: URLSession, ip: String, port: Int) async -> DiscoveredGateway? {
        guard let url = URL(string: "http://\(ip):\(port)/api/v1/health") else { return nil }
        do {
            let (data, resp) = try await session.data(from: url)
            guard let http = resp as? HTTPURLResponse, http.statusCode == 200 else { return nil }
            let payload = try JSONDecoder().decode(DiscoveryPayload.self, from: data)
            guard payload.service == "shaoying-gateway" else { return nil }
            return DiscoveredGateway(
                deviceId: payload.deviceId ?? "",
                displayName: payload.displayName ?? "哨影网关",
                vehicleName: payload.vehicleName ?? "",
                host: ip,
                port: payload.port ?? port,
                tailnetIP: payload.tailnetIP,
                source: "lan"
            )
        } catch {
            return nil
        }
    }

    private nonisolated static func probeUDP(broadcastTargets: [String], udpPort: UInt16, timeoutMs: Int32) -> [DiscoveredGateway] {
        let fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP)
        guard fd >= 0 else { return [] }
        defer { close(fd) }

        var yes: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_BROADCAST, &yes, socklen_t(MemoryLayout<Int32>.size))

        let magic = Array("SHAOYING_DISCOVER_V1".utf8)
        for target in broadcastTargets {
            var addr = sockaddr_in()
            addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
            addr.sin_family = sa_family_t(AF_INET)
            addr.sin_port = udpPort.bigEndian
            if inet_pton(AF_INET, target, &addr.sin_addr) == 1 {
                _ = withUnsafePointer(to: &addr) { ptr in
                    ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                        sendto(fd, magic, magic.count, 0, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
            }
        }

        var found: [DiscoveredGateway] = []
        let deadline = Date().addingTimeInterval(Double(timeoutMs) / 1000.0)
        var recvBuf = [UInt8](repeating: 0, count: 1024)

        while true {
            let remainMs = Int32(max(0, deadline.timeIntervalSinceNow * 1000.0))
            if remainMs <= 0 { break }

            var pfd = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            let ready = poll(&pfd, 1, remainMs)
            if ready <= 0 { break }

            var srcAddr = sockaddr_in()
            var srcLen = socklen_t(MemoryLayout<sockaddr_in>.size)
            let n = withUnsafeMutablePointer(to: &srcAddr) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                    recvfrom(fd, &recvBuf, recvBuf.count, 0, sa, &srcLen)
                }
            }
            if n <= 0 { continue }

            var ipBuf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
            var sinAddr = srcAddr.sin_addr
            guard inet_ntop(AF_INET, &sinAddr, &ipBuf, socklen_t(INET_ADDRSTRLEN)) != nil else { continue }
            let srcIP = String(cString: ipBuf)

            let data = Data(recvBuf[0..<n])
            guard let payload = try? JSONDecoder().decode(DiscoveryPayload.self, from: data),
                  payload.service == "shaoying-gateway" else { continue }

            found.append(DiscoveredGateway(
                deviceId: payload.deviceId ?? "",
                displayName: payload.displayName ?? "哨影网关",
                vehicleName: payload.vehicleName ?? "",
                host: srcIP,
                port: payload.port ?? 8080,
                tailnetIP: payload.tailnetIP,
                source: "udp"
            ))
        }
        return found
    }

    private struct LocalNetInfo {
        let ip: String
        let mask: String
        let broadcast: String?
    }

    private nonisolated static func localWiFiIPv4() -> LocalNetInfo? {
        var ifaddr: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&ifaddr) == 0, let first = ifaddr else { return nil }
        defer { freeifaddrs(ifaddr) }

        var fallback: LocalNetInfo?
        var cursor: UnsafeMutablePointer<ifaddrs>? = first
        while let current = cursor {
            defer { cursor = current.pointee.ifa_next }
            let flags = Int32(current.pointee.ifa_flags)
            guard (flags & IFF_UP) != 0, (flags & IFF_LOOPBACK) == 0,
                  let addr = current.pointee.ifa_addr,
                  addr.pointee.sa_family == UInt8(AF_INET) else { continue }

            let name = String(cString: current.pointee.ifa_name)
            guard let ip = ipv4String(from: addr) else { continue }
            // Skip CGNAT Tailscale (100.64.0.0/10) for LAN subnet scanning
            if ip.hasPrefix("100.") { continue }

            let mask = current.pointee.ifa_netmask.flatMap { ipv4String(from: $0) } ?? "255.255.255.0"
            let bcast = current.pointee.ifa_dstaddr.flatMap { ipv4String(from: $0) }
            let info = LocalNetInfo(ip: ip, mask: mask, broadcast: bcast)
            if name == "en0" { return info }
            if fallback == nil { fallback = info }
        }
        return fallback
    }

    private nonisolated static func ipv4String(from sa: UnsafePointer<sockaddr>) -> String? {
        var buf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
        return sa.withMemoryRebound(to: sockaddr_in.self, capacity: 1) { sin in
            var addr = sin.pointee.sin_addr
            guard inet_ntop(AF_INET, &addr, &buf, socklen_t(INET_ADDRSTRLEN)) != nil else { return nil }
            return String(cString: buf)
        }
    }

    private nonisolated static func broadcastAddresses(for wifi: LocalNetInfo?) -> [String] {
        var out = ["255.255.255.255"]
        if let b = wifi?.broadcast, !b.isEmpty, !out.contains(b) {
            out.insert(b, at: 0)
        }
        return out
    }

    private nonisolated static func candidateIPs(wifi: LocalNetInfo?) -> [String] {
        var seen = Set<String>()
        var list: [String] = []
        func add(_ ip: String) {
            if seen.insert(ip).inserted { list.append(ip) }
        }

        // Priority common F50 / router gateway IPs
        add("192.168.8.1")
        add("192.168.0.1")
        add("192.168.1.1")

        if let wifi {
            let parts = wifi.ip.split(separator: ".")
            if parts.count == 4 {
                let prefix = "\(parts[0]).\(parts[1]).\(parts[2])"
                add("\(prefix).1")
                for host in 2...254 {
                    let ip = "\(prefix).\(host)"
                    if ip != wifi.ip {
                        add(ip)
                    }
                }
            }
        }
        return list
    }
}
