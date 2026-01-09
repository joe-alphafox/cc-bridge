import Foundation

class ServerManager {
    var port: Int
    var onStatusChange: ((Bool) -> Void)?

    private var process: Process?
    private var outputPipe: Pipe?
    private var logBuffer = RingBuffer<String>(capacity: 500)
    private let queue = DispatchQueue(label: "com.ccbridge.server", qos: .userInitiated)

    var isRunning: Bool {
        process?.isRunning ?? false
    }

    init(port: Int) {
        self.port = port
        cleanupOrphanedProcesses()
    }

    func start() {
        guard !isRunning else { return }

        queue.async { [weak self] in
            self?.startProcess()
        }
    }

    func stop() {
        guard isRunning, let process = process else { return }

        // Try graceful termination first
        process.terminate()

        // Wait briefly, then force kill if needed
        queue.asyncAfter(deadline: .now() + 2) { [weak self] in
            if self?.process?.isRunning == true {
                self?.process?.interrupt()
            }
        }
    }

    func getLogs() -> String {
        logBuffer.all().joined(separator: "\n")
    }

    // MARK: - Private

    private func startProcess() {
        let binaryPath = findBinary()
        guard FileManager.default.fileExists(atPath: binaryPath) else {
            log("ERROR: ccbridge binary not found at \(binaryPath)")
            return
        }

        let process = Process()
        process.executableURL = URL(fileURLWithPath: binaryPath)
        process.arguments = ["--port", String(port)]

        // Set up environment
        var env = ProcessInfo.processInfo.environment
        env["CC_BRIDGE_PORT"] = String(port)
        process.environment = env

        // Capture output
        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = pipe
        self.outputPipe = pipe

        // Handle output
        pipe.fileHandleForReading.readabilityHandler = { [weak self] handle in
            let data = handle.availableData
            if !data.isEmpty, let output = String(data: data, encoding: .utf8) {
                self?.log(output.trimmingCharacters(in: .whitespacesAndNewlines))
            }
        }

        // Handle termination
        process.terminationHandler = { [weak self] _ in
            DispatchQueue.main.async {
                self?.log("Server stopped")
                self?.onStatusChange?(false)
            }
        }

        do {
            try process.run()
            self.process = process
            log("Server started on port \(port)")
            DispatchQueue.main.async { [weak self] in
                self?.onStatusChange?(true)
            }
        } catch {
            log("ERROR: Failed to start server: \(error.localizedDescription)")
        }
    }

    private func findBinary() -> String {
        // Check in app bundle first
        if let bundlePath = Bundle.main.path(forResource: "ccbridge", ofType: nil) {
            return bundlePath
        }

        // Check in Resources folder
        if let resourcePath = Bundle.main.resourcePath {
            let path = (resourcePath as NSString).appendingPathComponent("ccbridge")
            if FileManager.default.fileExists(atPath: path) {
                return path
            }
        }

        // Fallback to common locations
        let paths = [
            "/usr/local/bin/ccbridge",
            "/opt/homebrew/bin/ccbridge",
            NSHomeDirectory() + "/.local/bin/ccbridge"
        ]

        for path in paths {
            if FileManager.default.fileExists(atPath: path) {
                return path
            }
        }

        // Default (will fail gracefully)
        return Bundle.main.bundlePath + "/Contents/Resources/ccbridge"
    }

    private func cleanupOrphanedProcesses() {
        // Kill any orphaned ccbridge processes from previous runs
        let task = Process()
        task.executableURL = URL(fileURLWithPath: "/usr/bin/pkill")
        task.arguments = ["-f", "ccbridge.*--port"]
        try? task.run()
        task.waitUntilExit()
    }

    private func log(_ message: String) {
        let timestamp = ISO8601DateFormatter().string(from: Date())
        let logLine = "[\(timestamp)] \(message)"
        logBuffer.append(logLine)
        #if DEBUG
        print(logLine)
        #endif
    }
}

// MARK: - Ring Buffer

class RingBuffer<T> {
    private var array: [T?]
    private var writeIndex = 0
    private let capacity: Int
    private let lock = NSLock()

    init(capacity: Int) {
        self.capacity = capacity
        self.array = Array(repeating: nil, count: capacity)
    }

    func append(_ element: T) {
        lock.lock()
        defer { lock.unlock() }
        array[writeIndex % capacity] = element
        writeIndex += 1
    }

    func all() -> [T] {
        lock.lock()
        defer { lock.unlock() }

        if writeIndex < capacity {
            return array.prefix(writeIndex).compactMap { $0 }
        }

        // Buffer has wrapped
        var result: [T] = []
        let startIndex = writeIndex % capacity
        for i in 0..<capacity {
            if let element = array[(startIndex + i) % capacity] {
                result.append(element)
            }
        }
        return result
    }
}
