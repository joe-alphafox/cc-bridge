import Cocoa
import LaunchAtLogin
import UserNotifications
import Sparkle

class AppDelegate: NSObject, NSApplicationDelegate {
    private var statusItem: NSStatusItem!
    private var serverManager: ServerManager!
    private let updaterController: SPUStandardUpdaterController

    // Menu items
    private var statusMenuItem: NSMenuItem!
    private var portMenuItem: NSMenuItem!
    private var toggleMenuItem: NSMenuItem!
    private var launchAtLoginMenuItem: NSMenuItem!

    // Settings
    private let portKey = "CCBridgePort"
    private let autoStartKey = "CCBridgeAutoStart"
    private let hasLaunchedKey = "CCBridgeHasLaunched"
    private var currentPort: Int {
        get { UserDefaults.standard.integer(forKey: portKey).nonZero ?? 8321 }
        set { UserDefaults.standard.set(newValue, forKey: portKey) }
    }
    private var autoStartOnLaunch: Bool {
        get {
            // Default to true on first launch
            if !UserDefaults.standard.bool(forKey: hasLaunchedKey) {
                return true
            }
            return UserDefaults.standard.bool(forKey: autoStartKey)
        }
        set { UserDefaults.standard.set(newValue, forKey: autoStartKey) }
    }

    override init() {
        self.updaterController = SPUStandardUpdaterController(startingUpdater: true, updaterDelegate: nil, userDriverDelegate: nil)
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        setupNotifications()
        setupStatusItem()
        setupServerManager()

        // Auto-start if configured (defaults to true on first launch)
        if autoStartOnLaunch {
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.5) { [weak self] in
                self?.startServer()
            }
        }

        // Mark that app has launched (for first-launch defaults)
        if !UserDefaults.standard.bool(forKey: hasLaunchedKey) {
            UserDefaults.standard.set(true, forKey: hasLaunchedKey)
            // Also persist the default auto-start preference
            UserDefaults.standard.set(true, forKey: autoStartKey)
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        serverManager.stop()
    }

    // MARK: - Setup

    private func setupNotifications() {
        let center = UNUserNotificationCenter.current()
        center.requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)

        if let button = statusItem.button {
            button.image = loadMenuBarIcon()
            button.image?.isTemplate = true
        }

        let menu = NSMenu()

        // Status
        statusMenuItem = NSMenuItem(title: "Status: Stopped", action: nil, keyEquivalent: "")
        statusMenuItem.isEnabled = false
        menu.addItem(statusMenuItem)

        // Port display
        portMenuItem = NSMenuItem(title: "Port: \(currentPort)", action: nil, keyEquivalent: "")
        portMenuItem.isEnabled = false
        menu.addItem(portMenuItem)

        menu.addItem(NSMenuItem.separator())

        // Start/Stop
        toggleMenuItem = NSMenuItem(title: "Start Server", action: #selector(toggleServer), keyEquivalent: "s")
        toggleMenuItem.target = self
        menu.addItem(toggleMenuItem)

        // Change Port
        let changePortItem = NSMenuItem(title: "Change Port...", action: #selector(changePort), keyEquivalent: "p")
        changePortItem.target = self
        menu.addItem(changePortItem)

        menu.addItem(NSMenuItem.separator())

        // Auto-start on app launch
        let autoStartItem = NSMenuItem(title: "Start Server on App Launch", action: #selector(toggleAutoStart), keyEquivalent: "")
        autoStartItem.target = self
        autoStartItem.state = autoStartOnLaunch ? .on : .off
        menu.addItem(autoStartItem)

        // Launch at Login
        launchAtLoginMenuItem = NSMenuItem(title: "Launch at Login", action: #selector(toggleLaunchAtLogin), keyEquivalent: "")
        launchAtLoginMenuItem.target = self
        launchAtLoginMenuItem.state = LaunchAtLogin.isEnabled ? .on : .off
        menu.addItem(launchAtLoginMenuItem)

        menu.addItem(NSMenuItem.separator())

        // Copy URL
        let copyItem = NSMenuItem(title: "Copy Base URL", action: #selector(copyBaseURL), keyEquivalent: "c")
        copyItem.target = self
        menu.addItem(copyItem)

        // View Logs
        let logsItem = NSMenuItem(title: "View Logs...", action: #selector(viewLogs), keyEquivalent: "l")
        logsItem.target = self
        menu.addItem(logsItem)

        menu.addItem(NSMenuItem.separator())

        // Check for Updates
        let checkForUpdatesItem = NSMenuItem(title: "Check for Updates...", action: #selector(SPUStandardUpdaterController.checkForUpdates(_:)), keyEquivalent: "u")
        checkForUpdatesItem.target = updaterController
        menu.addItem(checkForUpdatesItem)

        menu.addItem(NSMenuItem.separator())

        // About
        let aboutItem = NSMenuItem(title: "About CC Bridge", action: #selector(showAbout), keyEquivalent: "")
        aboutItem.target = self
        menu.addItem(aboutItem)

        // Quit
        let quitItem = NSMenuItem(title: "Quit CC Bridge", action: #selector(quit), keyEquivalent: "q")
        quitItem.target = self
        menu.addItem(quitItem)

        statusItem.menu = menu
    }

    private func setupServerManager() {
        serverManager = ServerManager(port: currentPort)
        serverManager.onStatusChange = { [weak self] running in
            DispatchQueue.main.async {
                self?.updateUI(running: running)
            }
        }
    }

    // MARK: - UI Updates

    private func updateUI(running: Bool) {
        if running {
            statusMenuItem.title = "Status: Running"
            toggleMenuItem.title = "Stop Server"
        } else {
            statusMenuItem.title = "Status: Stopped"
            toggleMenuItem.title = "Start Server"
        }
        // Icon stays the same, just updates status text
        statusItem.button?.image = loadMenuBarIcon()
        statusItem.button?.image?.isTemplate = true
    }

    private func loadMenuBarIcon() -> NSImage? {
        // Try to load from bundle resources
        if let image = Bundle.main.image(forResource: "MenuBarIcon") {
            image.isTemplate = true
            return image
        }
        // Fallback to SF Symbol
        return NSImage(systemSymbolName: "network", accessibilityDescription: "CC Bridge")
    }

    // MARK: - Actions

    @objc private func toggleServer() {
        if serverManager.isRunning {
            stopServer()
        } else {
            startServer()
        }
    }

    private func startServer() {
        serverManager.port = currentPort
        serverManager.start()
        showNotification(title: "CC Bridge Started", body: "Server running on port \(currentPort)")
    }

    private func stopServer() {
        serverManager.stop()
        showNotification(title: "CC Bridge Stopped", body: "Server has been stopped")
    }

    @objc private func changePort() {
        let alert = NSAlert()
        alert.messageText = "Change Port"
        alert.informativeText = "Enter the port number for CC Bridge:"
        alert.alertStyle = .informational
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")

        let textField = NSTextField(frame: NSRect(x: 0, y: 0, width: 100, height: 24))
        textField.stringValue = String(currentPort)
        textField.placeholderString = "8321"
        alert.accessoryView = textField

        let response = alert.runModal()
        if response == .alertFirstButtonReturn {
            if let newPort = Int(textField.stringValue), newPort > 0 && newPort < 65536 {
                let wasRunning = serverManager.isRunning
                if wasRunning {
                    serverManager.stop()
                }
                currentPort = newPort
                portMenuItem.title = "Port: \(currentPort)"
                if wasRunning {
                    startServer()
                }
            } else {
                let errorAlert = NSAlert()
                errorAlert.messageText = "Invalid Port"
                errorAlert.informativeText = "Please enter a valid port number (1-65535)."
                errorAlert.alertStyle = .warning
                errorAlert.runModal()
            }
        }
    }

    @objc private func toggleAutoStart(_ sender: NSMenuItem) {
        autoStartOnLaunch = !autoStartOnLaunch
        sender.state = autoStartOnLaunch ? .on : .off
    }

    @objc private func toggleLaunchAtLogin() {
        LaunchAtLogin.isEnabled.toggle()
        launchAtLoginMenuItem.state = LaunchAtLogin.isEnabled ? .on : .off
    }

    @objc private func copyBaseURL() {
        let url = "http://localhost:\(currentPort)"
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(url, forType: .string)
        showNotification(title: "URL Copied", body: url)
    }

    @objc private func viewLogs() {
        let logs = serverManager.getLogs()

        let alert = NSAlert()
        alert.messageText = "CC Bridge Logs"
        alert.alertStyle = .informational
        alert.addButton(withTitle: "Close")
        alert.addButton(withTitle: "Copy")

        let scrollView = NSScrollView(frame: NSRect(x: 0, y: 0, width: 500, height: 300))
        let textView = NSTextView(frame: scrollView.bounds)
        textView.isEditable = false
        textView.font = NSFont.monospacedSystemFont(ofSize: 11, weight: .regular)
        textView.string = logs.isEmpty ? "No logs yet." : logs
        textView.autoresizingMask = [.width, .height]
        scrollView.documentView = textView
        scrollView.hasVerticalScroller = true
        alert.accessoryView = scrollView

        let response = alert.runModal()
        if response == .alertSecondButtonReturn {
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString(logs, forType: .string)
        }
    }

    @objc private func showAbout() {
        let version = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "dev"

        let alert = NSAlert()
        alert.messageText = "CC Bridge"
        alert.informativeText = """
        Version \(version)

        Anthropic API-compatible bridge using Claude CLI.

        Point your Anthropic SDK to:
        http://localhost:\(currentPort)

        This project is not affiliated with, endorsed by, or sponsored by Anthropic. Use at your own risk and ensure compliance with all applicable terms of service.
        """
        alert.alertStyle = .informational
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Open GitHub")

        let response = alert.runModal()
        if response == .alertSecondButtonReturn {
            if let url = URL(string: "https://github.com/ranaroussi/cc-bridge") {
                NSWorkspace.shared.open(url)
            }
        }
    }

    @objc private func quit() {
        serverManager.stop()
        NSApplication.shared.terminate(self)
    }

    // MARK: - Notifications

    private func showNotification(title: String, body: String) {
        let content = UNMutableNotificationContent()
        content.title = title
        content.body = body
        content.sound = .default

        let request = UNNotificationRequest(
            identifier: UUID().uuidString,
            content: content,
            trigger: nil
        )
        UNUserNotificationCenter.current().add(request)
    }
}

// MARK: - Helpers

extension Int {
    var nonZero: Int? {
        self != 0 ? self : nil
    }
}
