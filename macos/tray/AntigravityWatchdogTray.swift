import Cocoa
import Darwin

struct WatchdogSnapshot {
    var daemonRunning: Bool = false
    var globalState: String = "OFFLINE" // NORMAL, DEGRADED, TRIPPED, OFFLINE
    var tripId: String = ""
    var tripReason: String = ""
    var activeCount: Int = 0
    var pausedCount: Int = 0
    var behaviorEnabled: Bool = false
    var pid: Int = 0
}

final class WatchdogClient {
    let dataDir: String
    let socketPath: String
    let statePath: String
    let configPath: String
    let incidentsDir: String
    let logPath: String
    let nodeBin: String
    let cliPath: String

    init() {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        self.dataDir = ProcessInfo.processInfo.environment["WATCHDOG_DATA_DIR"]
            ?? "\(home)/.antigravity-watchdog-mac"
        self.socketPath = "\(dataDir)/watchdog.sock"
        self.statePath = "\(dataDir)/state.json"
        self.configPath = "\(dataDir)/config.json"
        self.incidentsDir = "\(dataDir)/incidents"
        self.logPath = "\(dataDir)/watchdog.log"
        let envNode = ProcessInfo.processInfo.environment["WATCHDOG_NODE_BIN"]
        if let envNode = envNode, FileManager.default.isExecutableFile(atPath: envNode) {
            self.nodeBin = envNode
        } else if FileManager.default.isExecutableFile(atPath: "/opt/homebrew/bin/node") {
            self.nodeBin = "/opt/homebrew/bin/node"
        } else if FileManager.default.isExecutableFile(atPath: "/usr/local/bin/node") {
            self.nodeBin = "/usr/local/bin/node"
        } else {
            self.nodeBin = "/usr/bin/node"
        }
        let envCli = ProcessInfo.processInfo.environment["WATCHDOG_CLI_PATH"]
        if let envCli = envCli, !envCli.isEmpty {
            self.cliPath = envCli
        } else {
            self.cliPath = "\(home)/.gemini/config/plugins/antigravity-watchdog-mac/bin/ag-watchdog.mjs"
        }
    }

    func sendIpc(_ payload: [String: Any], timeoutSec: Int = 2) -> [String: Any]? {
        guard let jsonData = try? JSONSerialization.data(withJSONObject: payload),
              let lineData = String(data: jsonData, encoding: .utf8)?.appending("\n").data(using: .utf8) else {
            return nil
        }

        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        if fd < 0 { return nil }
        defer { Darwin.close(fd) }

        var noSigPipe: Int32 = 1
        _ = setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))

        var tv = timeval(tv_sec: timeoutSec, tv_usec: 0)
        _ = withUnsafePointer(to: &tv) { ptr in
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, ptr, socklen_t(MemoryLayout<timeval>.size))
        }
        _ = withUnsafePointer(to: &tv) { ptr in
            setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, ptr, socklen_t(MemoryLayout<timeval>.size))
        }

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = Array(socketPath.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard pathBytes.count < maxLen else { return nil }
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            for (i, b) in pathBytes.enumerated() {
                buf[i] = b
            }
            buf[pathBytes.count] = 0
        }

        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let connectRes = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockPtr in
                Darwin.connect(fd, sockPtr, addrLen)
            }
        }
        guard connectRes == 0 else { return nil }

        let written = lineData.withUnsafeBytes { rawBuf -> Int in
            guard let base = rawBuf.baseAddress else { return -1 }
            return Darwin.write(fd, base, lineData.count)
        }
        guard written == lineData.count else { return nil }

        var received = Data()
        var chunk = [UInt8](repeating: 0, count: 4096)
        while true {
            let n = Darwin.read(fd, &chunk, chunk.count)
            if n <= 0 { break }
            received.append(chunk, count: n)
            if let nl = received.firstIndex(of: 0x0A) {
                let line = received.subdata(in: 0..<nl)
                if let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any] {
                    return obj
                }
                return nil
            }
            if received.count > 262_144 { break }
        }
        return nil
    }

    func runCliFallback(_ args: [String]) {
        guard FileManager.default.isExecutableFile(atPath: nodeBin),
              FileManager.default.fileExists(atPath: cliPath) else {
            return
        }
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: nodeBin)
        proc.arguments = [cliPath] + args
        proc.standardOutput = FileHandle.nullDevice
        proc.standardError = FileHandle.nullDevice
        do {
            try proc.run()
            proc.waitUntilExit()
        } catch {
            return
        }
    }

    func fetchSnapshot() -> WatchdogSnapshot {
        var snap = WatchdogSnapshot()
        if let reply = sendIpc(["op": "status"]),
           let ok = reply["ok"] as? Bool, ok,
           let st = reply["status"] as? [String: Any] {
            snap.daemonRunning = true
            snap.globalState = (st["globalState"] as? String) ?? "NORMAL"
            snap.tripId = (st["tripId"] as? String) ?? ""
            snap.tripReason = (st["tripReason"] as? String) ?? ""
            snap.activeCount = (st["activeConversations"] as? [Any])?.count ?? 0
            snap.pausedCount = (st["pausedCount"] as? Int) ?? 0
            snap.behaviorEnabled = (st["behaviorEnabled"] as? Bool) ?? false
            snap.pid = (st["pid"] as? Int) ?? 0
            return snap
        }

        // Offline fallback: read state.json and config.json directly
        if let stateData = FileManager.default.contents(atPath: statePath),
           let st = try? JSONSerialization.jsonObject(with: stateData) as? [String: Any] {
            let gs = (st["globalState"] as? String) ?? "NORMAL"
            snap.globalState = (gs == "TRIPPED") ? "TRIPPED" : "OFFLINE"
            snap.tripId = (st["tripId"] as? String) ?? ""
            snap.tripReason = (st["tripReason"] as? String) ?? ""
            if let paused = st["pausedConversations"] as? [String: Any] {
                snap.pausedCount = paused.count
            }
        }
        if let cfgData = FileManager.default.contents(atPath: configPath),
           let cfg = try? JSONSerialization.jsonObject(with: cfgData) as? [String: Any],
           let bg = cfg["behaviorGuard"] as? [String: Any],
           let en = bg["enabled"] as? Bool {
            snap.behaviorEnabled = en
        }
        return snap
    }

    func setBehaviorEnabled(_ enabled: Bool) {
        if sendIpc(["op": "set_behavior", "enabled": enabled]) == nil {
            runCliFallback(["behavior", enabled ? "on" : "off"])
        }
    }

    func trip(reason: String) {
        if sendIpc(["op": "trip", "reason": reason]) == nil {
            runCliFallback(["trip", reason])
        }
    }

    func unlock() {
        if sendIpc(["op": "unlock"]) == nil {
            runCliFallback(["unlock"])
        }
    }

    func resumeAllPaused() {
        if sendIpc(["op": "resume_all_conversations", "grantExtraBudget": true]) == nil {
            runCliFallback(["resume", "--all"])
        }
    }

    func restartDaemon() {
        let uid = getuid()
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: "/bin/launchctl")
        proc.arguments = ["kickstart", "-k", "gui/\(uid)/com.antigravity.watchdog.mac"]
        proc.standardOutput = FileHandle.nullDevice
        proc.standardError = FileHandle.nullDevice
        do {
            try proc.run()
            proc.waitUntilExit()
        } catch {
            return
        }
    }
}

final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    private let client = WatchdogClient()
    private let ioQueue = DispatchQueue(label: "com.antigravity.watchdog.tray.io")
    private var statusItem: NSStatusItem!
    private var pollTimer: Timer?
    private var snapshot = WatchdogSnapshot()

    private let menu = NSMenu()
    private let statusHeaderItem = NSMenuItem(title: "状态：检查中...", action: nil, keyEquivalent: "")
    private let detailItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let reasonItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private let domainCItem = NSMenuItem(title: "单任务行为保护 (Domain C)", action: #selector(toggleDomainC), keyEquivalent: "")
    private let resumePausedItem = NSMenuItem(title: "恢复全部暂停会话 (+50% 预算)", action: #selector(resumeAllPaused), keyEquivalent: "")
    private let tripItem = NSMenuItem(title: "紧急停止全部 Agent...", action: #selector(manualTrip), keyEquivalent: "")
    private let unlockItem = NSMenuItem(title: "手动解锁并恢复监控...", action: #selector(manualUnlock), keyEquivalent: "")

    func applicationDidFinishLaunching(_ notification: Notification) {
        signal(SIGPIPE, SIG_IGN)
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        setupMenu()
        statusItem.menu = menu
        refreshNow()
        startPolling()

        let wsCenter = NSWorkspace.shared.notificationCenter
        wsCenter.addObserver(self, selector: #selector(handleSleepNotice), name: NSWorkspace.willSleepNotification, object: nil)
        wsCenter.addObserver(self, selector: #selector(handleSleepNotice), name: NSWorkspace.screensDidSleepNotification, object: nil)
        wsCenter.addObserver(self, selector: #selector(handleWakeNotice), name: NSWorkspace.didWakeNotification, object: nil)
        wsCenter.addObserver(self, selector: #selector(handleWakeNotice), name: NSWorkspace.screensDidWakeNotification, object: nil)
    }

    private func startPolling() {
        pollTimer?.invalidate()
        let timer = Timer.scheduledTimer(withTimeInterval: 3.0, repeats: true) { [weak self] _ in
            self?.refreshNow()
        }
        timer.tolerance = 1.0
        pollTimer = timer
    }

    @objc private func handleSleepNotice() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    @objc private func handleWakeNotice() {
        refreshNow()
        startPolling()
    }

    private func setupMenu() {
        menu.delegate = self
        menu.autoenablesItems = false

        statusHeaderItem.isEnabled = false
        detailItem.isEnabled = false
        reasonItem.isEnabled = false
        reasonItem.isHidden = true

        domainCItem.target = self
        resumePausedItem.target = self
        resumePausedItem.isHidden = true
        tripItem.target = self
        unlockItem.target = self

        menu.addItem(statusHeaderItem)
        menu.addItem(detailItem)
        menu.addItem(reasonItem)
        menu.addItem(.separator())
        menu.addItem(domainCItem)
        menu.addItem(resumePausedItem)
        menu.addItem(.separator())
        menu.addItem(tripItem)
        menu.addItem(unlockItem)
        menu.addItem(.separator())

        let refreshItem = NSMenuItem(title: "立即刷新状态", action: #selector(refreshNow), keyEquivalent: "r")
        refreshItem.target = self
        menu.addItem(refreshItem)

        let openIncidents = NSMenuItem(title: "打开事故快照目录", action: #selector(openIncidentsDir), keyEquivalent: "")
        openIncidents.target = self
        menu.addItem(openIncidents)

        let openLog = NSMenuItem(title: "查看守护日志", action: #selector(openLogFile), keyEquivalent: "")
        openLog.target = self
        menu.addItem(openLog)

        let openCfg = NSMenuItem(title: "打开配置文件 (config.json)", action: #selector(openConfigFile), keyEquivalent: "")
        openCfg.target = self
        menu.addItem(openCfg)

        let restartItem = NSMenuItem(title: "重启后台守护进程", action: #selector(restartDaemon), keyEquivalent: "")
        restartItem.target = self
        menu.addItem(restartItem)

        menu.addItem(.separator())
        let quitItem = NSMenuItem(title: "退出托盘图标", action: #selector(quitTray), keyEquivalent: "q")
        quitItem.target = self
        menu.addItem(quitItem)
    }

    func menuWillOpen(_ menu: NSMenu) {
        refreshNow()
    }

    @objc private func refreshNow() {
        ioQueue.async { [weak self] in
            guard let self = self else { return }
            let snap = self.client.fetchSnapshot()
            DispatchQueue.main.async {
                self.snapshot = snap
                self.renderSnapshot(snap)
            }
        }
    }

    private func makeStatusIcon(state: String) -> NSImage {
        let size = NSSize(width: 18, height: 18)
        let img = NSImage(size: size, flipped: false) { rect in
            // Outer subtle shield-circle ring
            let ringRect = NSRect(x: 2, y: 2, width: 14, height: 14)
            let ring = NSBezierPath(ovalIn: ringRect)
            NSColor.labelColor.withAlphaComponent(0.32).setStroke()
            ring.lineWidth = 1.4
            ring.stroke()

            // Vivid inner status dot
            let dotColor: NSColor
            switch state {
            case "NORMAL":
                dotColor = NSColor(calibratedRed: 0.16, green: 0.78, blue: 0.36, alpha: 1.0)
            case "DEGRADED":
                dotColor = NSColor(calibratedRed: 0.96, green: 0.68, blue: 0.10, alpha: 1.0)
            case "TRIPPED":
                dotColor = NSColor(calibratedRed: 0.92, green: 0.22, blue: 0.20, alpha: 1.0)
            default:
                dotColor = NSColor(calibratedWhite: 0.55, alpha: 1.0)
            }
            let dotRect = NSRect(x: 4.5, y: 4.5, width: 9, height: 9)
            let dot = NSBezierPath(ovalIn: dotRect)
            dotColor.setFill()
            dot.fill()
            return true
        }
        img.isTemplate = false
        return img
    }

    private func renderSnapshot(_ snap: WatchdogSnapshot) {
        if let btn = statusItem.button {
            btn.image = makeStatusIcon(state: snap.globalState)
            btn.imagePosition = .imageOnly
            let stateText: String
            switch snap.globalState {
            case "NORMAL": stateText = "正常防护中"
            case "DEGRADED": stateText = "网络波动观察中"
            case "TRIPPED": stateText = "已熔断锁定"
            default: stateText = "守护进程未运行"
            }
            btn.toolTip = "Antigravity Watchdog：\(stateText) | Domain C：\(snap.behaviorEnabled ? "开启" : "关闭")"
        }

        switch snap.globalState {
        case "NORMAL":
            statusHeaderItem.title = "状态：🟢 正常防护中 (NORMAL)"
        case "DEGRADED":
            statusHeaderItem.title = "状态：🟡 网络波动观察中 (DEGRADED)"
        case "TRIPPED":
            let idPart = snap.tripId.isEmpty ? "TRIPPED" : snap.tripId
            statusHeaderItem.title = "状态：🔴 已全局熔断 (\(idPart))"
        default:
            statusHeaderItem.title = "状态：⚪ 守护进程未运行 (OFFLINE)"
        }

        let dcText = snap.behaviorEnabled ? "已开启" : "已关闭"
        let pidPart = snap.daemonRunning ? " · PID \(snap.pid)" : ""
        detailItem.title = "活跃会话：\(snap.activeCount) · Domain C：\(dcText)\(pidPart)"

        if snap.globalState == "TRIPPED", !snap.tripReason.isEmpty {
            let trimmed = snap.tripReason.count > 44
                ? String(snap.tripReason.prefix(44)) + "…"
                : snap.tripReason
            reasonItem.title = "原因：\(trimmed)"
            reasonItem.isHidden = false
        } else {
            reasonItem.isHidden = true
        }

        domainCItem.state = snap.behaviorEnabled ? .on : .off
        domainCItem.isEnabled = true

        if snap.pausedCount > 0 {
            resumePausedItem.title = "恢复全部暂停会话 (\(snap.pausedCount) 个，+50% 预算)"
            resumePausedItem.isHidden = false
            resumePausedItem.isEnabled = true
        } else {
            resumePausedItem.isHidden = true
        }

        tripItem.isEnabled = (snap.globalState != "TRIPPED")
        unlockItem.isEnabled = (snap.globalState == "TRIPPED")
    }

    @objc private func toggleDomainC() {
        let nextEnabled = !snapshot.behaviorEnabled
        ioQueue.async { [weak self] in
            guard let self = self else { return }
            self.client.setBehaviorEnabled(nextEnabled)
            let snap = self.client.fetchSnapshot()
            DispatchQueue.main.async {
                self.snapshot = snap
                self.renderSnapshot(snap)
            }
        }
    }

    @objc private func resumeAllPaused() {
        ioQueue.async { [weak self] in
            guard let self = self else { return }
            self.client.resumeAllPaused()
            let snap = self.client.fetchSnapshot()
            DispatchQueue.main.async {
                self.snapshot = snap
                self.renderSnapshot(snap)
            }
        }
    }

    @objc private func manualTrip() {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "确认紧急停止全部 Agent？"
        alert.informativeText = "触发全局熔断后，所有对话和工具调用将被立即拦截，直到你手动点击解锁才会恢复。"
        alert.addButton(withTitle: "立即熔断")
        alert.addButton(withTitle: "取消")
        if alert.runModal() == .alertFirstButtonReturn {
            ioQueue.async { [weak self] in
                guard let self = self else { return }
                self.client.trip(reason: "托盘手动触发紧急熔断")
                let snap = self.client.fetchSnapshot()
                DispatchQueue.main.async {
                    self.snapshot = snap
                    self.renderSnapshot(snap)
                }
            }
        }
    }

    @objc private func manualUnlock() {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.alertStyle = .informational
        alert.messageText = "确认手动解锁并恢复监控？"
        let reasonLine = snapshot.tripReason.isEmpty ? "" : "\n上次熔断原因：\(snapshot.tripReason)"
        alert.informativeText = "请确认网络/VPN 及账号状态已恢复正常后再解锁。\(reasonLine)"
        alert.addButton(withTitle: "确认解锁")
        alert.addButton(withTitle: "取消")
        if alert.runModal() == .alertFirstButtonReturn {
            ioQueue.async { [weak self] in
                guard let self = self else { return }
                self.client.unlock()
                let snap = self.client.fetchSnapshot()
                DispatchQueue.main.async {
                    self.snapshot = snap
                    self.renderSnapshot(snap)
                }
            }
        }
    }

    @objc private func openIncidentsDir() {
        try? FileManager.default.createDirectory(atPath: client.incidentsDir, withIntermediateDirectories: true)
        NSWorkspace.shared.open(URL(fileURLWithPath: client.incidentsDir))
    }

    @objc private func openLogFile() {
        if FileManager.default.fileExists(atPath: client.logPath) {
            NSWorkspace.shared.open(URL(fileURLWithPath: client.logPath))
        } else {
            NSWorkspace.shared.open(URL(fileURLWithPath: client.dataDir))
        }
    }

    @objc private func openConfigFile() {
        if FileManager.default.fileExists(atPath: client.configPath) {
            NSWorkspace.shared.open(URL(fileURLWithPath: client.configPath))
        } else {
            NSWorkspace.shared.open(URL(fileURLWithPath: client.dataDir))
        }
    }

    @objc private func restartDaemon() {
        ioQueue.async { [weak self] in
            guard let self = self else { return }
            self.client.restartDaemon()
            Thread.sleep(forTimeInterval: 0.8)
            let snap = self.client.fetchSnapshot()
            DispatchQueue.main.async {
                self.snapshot = snap
                self.renderSnapshot(snap)
            }
        }
    }

    @objc private func quitTray() {
        NSApp.terminate(nil)
    }
}

// Prevent duplicate menu bar icons if launched manually while already running
let currentPid = ProcessInfo.processInfo.processIdentifier
let others = NSRunningApplication.runningApplications(withBundleIdentifier: "com.antigravity.watchdog.mac.tray")
    .filter { $0.processIdentifier != currentPid }
if !others.isEmpty {
    exit(0)
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
