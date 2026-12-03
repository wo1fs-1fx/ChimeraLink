import Foundation

/// Splits a byte stream into lines ("\n" or "\r\n"), buffering a partial last line until
/// the rest arrives. A line longer than `maxLine` bytes is emitted in pieces so a runaway
/// writer cannot make the buffer grow without bound. Invalid UTF-8 is replaced, never
/// rejected. Not thread-safe: feed it from one serial context.
struct LineBuffer {
    let maxLine: Int
    private var pending = Data()

    init(maxLine: Int = 1 << 20) {
        self.maxLine = max(1, maxLine)
    }

    /// Appends `data` and returns every line it completed (without terminators).
    mutating func append(_ data: Data) -> [String] {
        pending.append(data)
        var lines: [String] = []
        var start = pending.startIndex
        while let newline = pending[start...].firstIndex(of: 0x0A) {
            var end = newline
            if end > start, pending[end - 1] == 0x0D { end -= 1 }
            lines.append(String(decoding: pending[start..<end], as: UTF8.self))
            start = newline + 1
        }
        pending = Data(pending[start...])
        while pending.count > maxLine {
            lines.append(String(decoding: pending.prefix(maxLine), as: UTF8.self))
            pending = Data(pending.dropFirst(maxLine))
        }
        return lines
    }

    /// Returns the unterminated tail at end of stream (nil if there is none) and resets.
    mutating func finish() -> String? {
        defer { pending.removeAll() }
        guard !pending.isEmpty else { return nil }
        var tail = pending[...]
        if tail.last == 0x0D { tail = tail.dropLast() }
        return String(decoding: tail, as: UTF8.self)
    }
}
