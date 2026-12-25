import Foundation

#if canImport(MetricKit) && os(iOS)
import MetricKit

/// Zero-observer-effect passive telemetry subscriber using Apple's built-in
/// `MetricKit`. iOS already collects 24-hour energy, CPU, and GPS-by-accuracy
/// metrics for Settings -> Battery whether we subscribe or not; subscribing
/// simply records Apple's daily OS report to `metrickit-daily.jsonl` and
/// `sync.log` with zero extra wakeups, timers, or GPS activity.
public final class PassiveEnergyTelemetryObserver: NSObject, MXMetricManagerSubscriber, @unchecked Sendable {
    private let outputFileURL: URL
    private let diagnosticLog: MobileSyncDiagnosticLog
    private let writeLock = NSLock()
    private var isSubscribed = false

    public init(baseDirectoryURL: URL, diagnosticLog: MobileSyncDiagnosticLog) {
        self.outputFileURL = baseDirectoryURL.appendingPathComponent("metrickit-daily.jsonl", isDirectory: false)
        self.diagnosticLog = diagnosticLog
        super.init()
    }

    public func start() {
        guard !isSubscribed else { return }
        isSubscribed = true
        MXMetricManager.shared.add(self)
    }

    public func didReceive(_ payloads: [MXMetricPayload]) {
        for payload in payloads {
            let summary = buildSummary(from: payload)
            appendJSONLine(summary)
            let logLine = formatLogLine(summary)
            let log = diagnosticLog
            Task {
                await log.record(category: "metrickit", message: logLine)
            }
        }
    }

    private struct DailyTelemetryRecord: Codable {
        let windowStartISO: String
        let windowEndISO: String
        let bestAccuracyLocationSeconds: Double
        let tenMetersLocationSeconds: Double
        let hundredMetersLocationSeconds: Double
        let cumulativeCPUTimeSeconds: Double
        let foregroundSeconds: Double
        let backgroundSeconds: Double
        let peakMemoryMegabytes: Double
    }

    private func buildSummary(from payload: MXMetricPayload) -> DailyTelemetryRecord {
        let formatter = ISO8601DateFormatter()
        let location = payload.locationActivityMetrics
        let bestSec = location?.cumulativeBestAccuracyTime.converted(to: .seconds).value ?? 0
        let tenMSec = location?.cumulativeNearestTenMetersAccuracyTime.converted(to: .seconds).value ?? 0
        let hundredMSec = location?.cumulativeHundredMetersAccuracyTime.converted(to: .seconds).value ?? 0
        let cpuSec = payload.cpuMetrics?.cumulativeCPUTime.converted(to: .seconds).value ?? 0
        let fgSec = payload.applicationTimeMetrics?.cumulativeForegroundTime.converted(to: .seconds).value ?? 0
        let bgSec = payload.applicationTimeMetrics?.cumulativeBackgroundTime.converted(to: .seconds).value ?? 0
        let peakMemMB = payload.memoryMetrics?.peakMemoryUsage.converted(to: .megabytes).value ?? 0
        return DailyTelemetryRecord(
            windowStartISO: formatter.string(from: payload.timeStampBegin),
            windowEndISO: formatter.string(from: payload.timeStampEnd),
            bestAccuracyLocationSeconds: bestSec,
            tenMetersLocationSeconds: tenMSec,
            hundredMetersLocationSeconds: hundredMSec,
            cumulativeCPUTimeSeconds: cpuSec,
            foregroundSeconds: fgSec,
            backgroundSeconds: bgSec,
            peakMemoryMegabytes: peakMemMB
        )
    }

    private func appendJSONLine(_ record: DailyTelemetryRecord) {
        guard let jsonData = try? JSONEncoder().encode(record),
              var line = String(data: jsonData, encoding: .utf8) else {
            return
        }
        line.append("\n")
        guard let bytes = line.data(using: .utf8) else { return }
        writeLock.lock()
        defer { writeLock.unlock() }
        try? FileManager.default.createDirectory(
            at: outputFileURL.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        if FileManager.default.fileExists(atPath: outputFileURL.path),
           let handle = try? FileHandle(forWritingTo: outputFileURL) {
            _ = try? handle.seekToEnd()
            try? handle.write(contentsOf: bytes)
            try? handle.close()
        } else {
            try? bytes.write(to: outputFileURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        }
    }

    private func formatLogLine(_ record: DailyTelemetryRecord) -> String {
        String(
            format: "24h window=%@..%@ gpsBest=%.0fs gps10m=%.0fs cpu=%.1fs bg=%.0fs peakMem=%.1fMB",
            record.windowStartISO,
            record.windowEndISO,
            record.bestAccuracyLocationSeconds,
            record.tenMetersLocationSeconds,
            record.cumulativeCPUTimeSeconds,
            record.backgroundSeconds,
            record.peakMemoryMegabytes
        )
    }
}
#endif
