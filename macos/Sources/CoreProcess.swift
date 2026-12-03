import Foundation

/// Receives the core's messages and lifecycle events (always on the main thread).
@MainActor
protocol CoreProcessDelegate: AnyObject {
    /// A `CHIMERALINK {json}` message arrived.
    func core(_ core: CoreProcess, didSend message: CoreMessage)
    /// The core exited unexpectedly; `willRestart` tells whether a restart is scheduled.
    func coreDidStop(_ core: CoreProcess, willRestart: Bool)
    /// The core exited normally (status 0) on its own, e.g. `chimeralink quit` or a hand-off
    /// to an already running instance: the app should quit too.
    func coreDidFinish(_ core: CoreProcess)
    /// The core kept failing (see `RestartPolicy`); no more restarts are scheduled.
    func coreDidGiveUp(_ core: CoreProcess)
}

/// Runs and supervises `chimeralink-core serve --shell=mac` (SPEC §5).
///
/// The core's stdin is a pipe the shell keeps open for its whole life; the core exits on
/// EOF, so it never outlives the shell even if the shell crashes. Stdout lines starting
/// with `CHIMERALINK ` are decoded as messages; every other stdout line and all of stderr go
/// to `ShellLog`. Unexpected exits are retried with `RestartPolicy` back-off.
@MainActor
final class CoreProcess {
    weak var delegate: CoreProcessDelegate?

    let executableURL: URL
    let arguments: [String]

    private var process: Process?
    private var stdinWriter: FileHandle?
    private var generation = 0
    private var policy = RestartPolicy()
    private var restartWork: DispatchWorkItem?
    private var stopping = false
    private var stopCompletions: [() -> Void] = []

    init(executableURL: URL, arguments: [String] = ["serve", "--shell=mac"]) {
        self.executableURL = executableURL
        self.arguments = arguments
    }

    /// Whether a core process is currently running.
    var isRunning: Bool { process?.isRunning ?? false }

    /// Starts the core unless it is already running or the shell is shutting down.
    func start() {
        guard process == nil, !stopping else { return }
        restartWork?.cancel()
        restartWork = nil
        generation += 1
        let gen = generation

        let proc = Process()
        proc.executableURL = executableURL
        proc.arguments = arguments
        proc.qualityOfService = .userInitiated
        let input = Pipe(), output = Pipe(), errors = Pipe()
        // Our ends of the pipes must not leak into the core (or a later restart of it):
        // a core holding the write end of its own stdin would never see EOF.
        for fd in [input.fileHandleForWriting.fileDescriptor,
                   output.fileHandleForReading.fileDescriptor,
                   errors.fileHandleForReading.fileDescriptor] {
            _ = fcntl(fd, F_SETFD, FD_CLOEXEC)
        }
        proc.standardInput = input
        proc.standardOutput = output
        proc.standardError = errors

        // The pipe readers and the termination handler hold the core strongly only until
        // EOF / exit, when Foundation releases them.
        let core = self
        LineReader(handle: output.fileHandleForReading) { line in
            guard let message = CoreMessage.parse(line) else {
                if line.hasPrefix(CoreMessage.linePrefix) {
                    ShellLog.info("ignored malformed core message (\(line.utf8.count) bytes)")
                } else {
                    ShellLog.core(line)
                }
                return
            }
            DispatchQueue.main.async { core.deliver(message, generation: gen) }
        }.start()
        LineReader(handle: errors.fileHandleForReading) { line in ShellLog.core(line) }.start()

        proc.terminationHandler = { p in
            let status = p.terminationStatus
            let reason = p.terminationReason
            DispatchQueue.main.async { core.handleExit(generation: gen, status: status, reason: reason) }
        }

        do {
            try proc.run()
        } catch {
            ShellLog.info("cannot start \(executableURL.path): \(error.localizedDescription)")
            output.fileHandleForReading.readabilityHandler = nil
            errors.fileHandleForReading.readabilityHandler = nil
            try? input.fileHandleForWriting.close()
            scheduleRestartOrGiveUp()
            return
        }
        process = proc
        stdinWriter = input.fileHandleForWriting
        ShellLog.info("core started: pid \(proc.processIdentifier)")
    }

    /// Forgets earlier failures and starts the core again (the alert's "Try Again").
    func restartAfterGivingUp() {
        policy.reset()
        start()
    }

    /// Stops the core for good: closes its stdin (the core exits on EOF), sends SIGTERM
    /// and, if it is still running after `timeout` seconds, SIGKILL. `completion` runs on
    /// the main thread once the process is gone. No restarts happen afterwards.
    func stop(timeout: TimeInterval = 3, completion: @escaping () -> Void) {
        stopping = true
        restartWork?.cancel()
        restartWork = nil
        guard let proc = process, proc.isRunning else {
            process = nil
            completion()
            return
        }
        stopCompletions.append(completion)
        guard stopCompletions.count == 1 else { return }  // a stop is already under way

        ShellLog.info("stopping core: pid \(proc.processIdentifier)")
        try? stdinWriter?.close()
        stdinWriter = nil
        proc.terminate()
        DispatchQueue.main.asyncAfter(deadline: .now() + timeout) { [weak self] in
            guard let self, !self.stopCompletions.isEmpty else { return }
            // Still our child (unreaped processes keep their pid), so the pid is safe to signal.
            if let p = self.process, p.isRunning {
                ShellLog.info("core ignored SIGTERM for \(Int(timeout)) s; sending SIGKILL")
                kill(p.processIdentifier, SIGKILL)
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) { [weak self] in self?.finishStop() }
        }
    }

    /// Last-resort synchronous shutdown used while the app is exiting: closes stdin and
    /// sends SIGTERM without waiting.
    func terminateImmediately() {
        stopping = true
        restartWork?.cancel()
        try? stdinWriter?.close()
        stdinWriter = nil
        if let p = process, p.isRunning { p.terminate() }
    }

    // MARK: - Private

    private func deliver(_ message: CoreMessage, generation gen: Int) {
        guard gen == generation, !stopping else { return }
        delegate?.core(self, didSend: message)
    }

    private func handleExit(generation gen: Int, status: Int32, reason: Process.TerminationReason) {
        guard gen == generation else { return }
        process = nil
        try? stdinWriter?.close()
        stdinWriter = nil
        let how = reason == .exit ? "exited with status \(status)" : "was killed by signal \(status)"
        ShellLog.info("core \(how)")
        if stopping {
            finishStop()
            return
        }
        if reason == .exit && status == 0 {
            delegate?.coreDidFinish(self)
            return
        }
        scheduleRestartOrGiveUp()
    }

    private func scheduleRestartOrGiveUp() {
        guard let delay = policy.recordFailure() else {
            ShellLog.info("core failed \(policy.recentFailures.count) times within \(Int(RestartPolicy.window)) s; giving up")
            delegate?.coreDidStop(self, willRestart: false)
            delegate?.coreDidGiveUp(self)
            return
        }
        ShellLog.info("restarting core in \(Int(delay)) s")
        delegate?.coreDidStop(self, willRestart: true)
        let work = DispatchWorkItem { [weak self] in
            self?.restartWork = nil
            self?.start()
        }
        restartWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: work)
    }

    private func finishStop() {
        process = nil
        let completions = stopCompletions
        stopCompletions.removeAll()
        completions.forEach { $0() }
    }
}

/// Reads a pipe on a background queue and calls `onLine` for every complete line, then
/// for the unterminated tail at EOF. Retained by the handle's readability handler until EOF.
final class LineReader: @unchecked Sendable {
    private let handle: FileHandle
    private let onLine: (String) -> Void
    private let lock = NSLock()
    private var buffer = LineBuffer()

    init(handle: FileHandle, onLine: @escaping (String) -> Void) {
        self.handle = handle
        self.onLine = onLine
    }

    func start() {
        handle.readabilityHandler = { [self] h in
            let data = h.availableData
            if data.isEmpty {
                h.readabilityHandler = nil
                lock.lock()
                let tail = buffer.finish()
                lock.unlock()
                if let tail, !tail.isEmpty { onLine(tail) }
                return
            }
            lock.lock()
            let lines = buffer.append(data)
            lock.unlock()
            lines.forEach(onLine)
        }
    }
}
