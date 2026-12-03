import Foundation

/// Restart back-off for a core that exits unexpectedly: the 1st…5th failure within a
/// two-minute window is followed by a restart after 1, 2, 4, 8 and 16 seconds; a 6th
/// failure inside the window (i.e. five failed restarts in a row) means give up.
/// Failures older than the window are forgotten, so a core that crashes once a day is
/// always restarted after one second.
struct RestartPolicy {
    static let delays: [TimeInterval] = [1, 2, 4, 8, 16]
    static let window: TimeInterval = 120

    private(set) var recentFailures: [Date] = []

    /// Records a failure at `now` and returns how long to wait before restarting, or nil
    /// when the core should not be restarted any more.
    mutating func recordFailure(at now: Date = Date()) -> TimeInterval? {
        recentFailures.removeAll { now.timeIntervalSince($0) >= Self.window || now < $0 }
        recentFailures.append(now)
        guard recentFailures.count <= Self.delays.count else { return nil }
        return Self.delays[recentFailures.count - 1]
    }

    /// Forgets all failures (used for a manual "Try Again").
    mutating func reset() {
        recentFailures.removeAll()
    }
}
