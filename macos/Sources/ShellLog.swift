import Foundation

/// The shell's log file, ~/Library/Logs/ChimeraLink/shell.log (rotated to shell.log.1 at
/// 5 MB). It receives the shell's own messages plus the core's stderr and its non-message
/// stdout lines. Safe to call from any thread: lines are written in order on a private
/// serial queue. Secrets (the local API token) must never be passed in.
enum ShellLog {
    static let directory = FileManager.default.homeDirectoryForCurrentUser
        .appendingPathComponent("Library/Logs/ChimeraLink", isDirectory: true)
    static let fileURL = directory.appendingPathComponent("shell.log")

    private static let maxBytes: UInt64 = 5 << 20
    private static let queue = DispatchQueue(label: "engineering.chimera.link.shell.log", qos: .utility)
    private static let mirrorToStderr = isatty(STDERR_FILENO) != 0
    // Only used on `queue`.
    nonisolated(unsafe) private static let timestamp: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
    // Only touched on `queue`.
    nonisolated(unsafe) private static var handle: FileHandle?
    nonisolated(unsafe) private static var size: UInt64 = 0

    /// Logs a message from the shell itself.
    static func info(_ message: String) { write("shell", message) }

    /// Logs a line written by the core (stdout log line or stderr).
    static func core(_ line: String) { write("core", line) }

    static func write(_ tag: String, _ message: String) {
        let now = Date()
        queue.async {
            let text = "\(timestamp.string(from: now)) [\(tag)] \(message)\n"
            append(Data(text.utf8))
            if mirrorToStderr { FileHandle.standardError.write(Data(text.utf8)) }
        }
    }

    /// Blocks until every queued line has been written (call before exiting).
    static func flush() {
        queue.sync {}
    }

    private static func append(_ data: Data) {
        if handle == nil { open() }
        guard let handle else { return }
        do {
            try handle.write(contentsOf: data)
        } catch {
            try? handle.close()
            self.handle = nil
            return
        }
        size += UInt64(data.count)
        if size > maxBytes { rotate() }
    }

    private static func open() {
        try? FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        // O_APPEND keeps lines intact even if two shells ever write at the same time;
        // O_CLOEXEC keeps the descriptor out of the core.
        let fd = Darwin.open(fileURL.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return }
        var info = stat()
        size = fstat(fd, &info) == 0 ? UInt64(max(0, info.st_size)) : 0
        handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        if size > maxBytes { rotate() }
    }

    private static func rotate() {
        try? handle?.close()
        handle = nil
        let previous = directory.appendingPathComponent("shell.log.1")
        try? FileManager.default.removeItem(at: previous)
        try? FileManager.default.moveItem(at: fileURL, to: previous)
        size = 0
        let fd = Darwin.open(fileURL.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return }
        handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
    }
}
