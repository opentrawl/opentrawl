#if canImport(CoreLocation) && os(iOS)
import CoreLocation
import Foundation
import TrawlClient
import UIKit

public enum LocationAuthorizationSummary: Sendable, Equatable {
    case notDetermined
    case deniedOrRestricted
    case whenInUseOnly
    case always
}

@MainActor
public final class LocationExportCollector: NSObject, @preconcurrency CLLocationManagerDelegate {
    private let manager = CLLocationManager()
    private let outbox: DurableStreamIngestOutbox
    private let deviceName: String
    private let diagnosticLog: MobileSyncDiagnosticLog
    private let onUploadDue: @MainActor () -> Void
    private var session: CLServiceSession?
    private var updates: Task<Void, Never>?
    private var isEnabled = false
    private var segment = UUID()
    private var observationsSinceUpload = 0
    private var lastUploadAttempt: ContinuousClock.Instant?
    private var previousState: CaptureState?

    public var onAuthorizationChanged: (@MainActor (LocationAuthorizationSummary) -> Void)?

    public init(
        outbox: DurableStreamIngestOutbox,
        deviceName: String,
        diagnosticLog: MobileSyncDiagnosticLog,
        onUploadDue: @escaping @MainActor () -> Void
    ) {
        self.outbox = outbox
        self.deviceName = deviceName
        self.diagnosticLog = diagnosticLog
        self.onUploadDue = onUploadDue
        super.init()
        manager.delegate = self
    }

    public var authorizationSummary: LocationAuthorizationSummary {
        switch manager.authorizationStatus {
        case .notDetermined: .notDetermined
        case .authorizedWhenInUse: .whenInUseOnly
        case .authorizedAlways: .always
        default: .deniedOrRestricted
        }
    }

    public func configure(enabled: Bool) {
        isEnabled = enabled
        if enabled && authorizationSummary == .notDetermined {
            manager.requestWhenInUseAuthorization()
        }
        updateSession()
    }

    public func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        onAuthorizationChanged?(authorizationSummary)
        if isEnabled { updateSession() }
    }

    private func updateSession() {
        guard isEnabled, authorizationSummary == .always || authorizationSummary == .whenInUseOnly else {
            updates?.cancel()
            updates = nil
            session?.invalidate()
            session = nil
            manager.stopMonitoringVisits()
            manager.stopMonitoringSignificantLocationChanges()
            previousState = nil
            segment = UUID()
            if observationsSinceUpload > 0 { requestUpload() }
            return
        }

        // Retake the previously enabled session at launch, including a Core
        // Location relaunch. Never restart GPS from a network callback.
        if authorizationSummary == .always {
            if session == nil {
                session = CLServiceSession(authorization: .always)
                manager.startMonitoringVisits()
                manager.startMonitoringSignificantLocationChanges()
            }
        } else {
            session?.invalidate()
            session = nil
            manager.stopMonitoringVisits()
            manager.stopMonitoringSignificantLocationChanges()
            manager.requestAlwaysAuthorization()
        }
        guard updates == nil else { return }
        UIDevice.current.isBatteryMonitoringEnabled = true
        updates = Task { [weak self] in
            defer { if !Task.isCancelled { self?.updates = nil } }
            do {
                for try await update in CLLocationUpdate.liveUpdates() {
                    guard !Task.isCancelled, let self else { return }
                    await self.accept(update)
                }
            } catch {
                if !Task.isCancelled {
                    await self?.diagnosticLog.record(category: "location", message: "Live updates stopped: \((error as NSError).code)")
                }
            }
        }
    }

    private enum CaptureState: String {
        case tracking, stationary, unavailable, insufficientlyInUse, denied, accuracyLimited

        init(_ update: CLLocationUpdate) {
            if update.authorizationDenied || update.authorizationDeniedGlobally || update.authorizationRestricted {
                self = .denied
            } else if update.insufficientlyInUse {
                self = .insufficientlyInUse
            } else if update.stationary {
                self = .stationary
            } else if update.accuracyLimited {
                self = .accuracyLimited
            } else if update.locationUnavailable {
                self = .unavailable
            } else {
                self = .tracking
            }
        }
    }

    private func accept(_ update: CLLocationUpdate) async {
        let state = CaptureState(update)
        let changed = state != previousState
        if changed {
            if previousState != nil && previousState != .tracking { segment = UUID() }
            previousState = state
            Task { await diagnosticLog.record(category: "location", message: "Live updates: \(state.rawValue)") }
        }
        let points = update.location.flatMap { locationPoint(from: $0, deviceName: deviceName) }
        await persist(points: points.map { [$0] } ?? [], flush: changed && state != .tracking)
    }

    // Significant-change and visit events can arrive independently of the
    // live sequence. Preserve the observations even while the sequence pauses.
    public func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard isEnabled else { return }
        let points = locations.compactMap { locationPoint(from: $0, deviceName: deviceName) }
        Task { await persist(points: points, flush: true) }
    }

    public func locationManager(_ manager: CLLocationManager, didVisit visit: CLVisit) {
        guard isEnabled, let observation = locationVisit(from: visit, deviceName: deviceName) else { return }
        Task { await persist(visits: [observation], flush: true) }
    }

    public func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        let code = (error as NSError).code
        Task { await diagnosticLog.record(category: "location", message: "Location manager error: \(code)") }
    }

    private func persist(
        points: [Trawl_Location_LocationPoint] = [],
        visits: [Trawl_Location_LocationVisit] = [],
        flush: Bool
    ) async {
        if !points.isEmpty || !visits.isEmpty {
            var observations = Trawl_Location_LocationExportBatch()
            observations.deviceName = deviceName
            observations.points = points
            for index in observations.points.indices {
                observations.points[index].trackSegmentIdentifier = segment.uuidString
            }
            observations.visits = visits
            do {
                try await outbox.saveLocationObservations(observations)
                observationsSinceUpload += points.count + visits.count
            } catch {
                await diagnosticLog.record(category: "location", message: "Local write failed: \((error as NSError).code)")
                requestUpload()
                return
            }
        }
        // The thresholds only govern radio use. Every callback is already
        // committed and can also drain on reconnection or app lifecycle events.
        let elapsed = lastUploadAttempt.map { $0.duration(to: .now) >= .seconds(60) } ?? true
        if observationsSinceUpload > 0 && (flush || observationsSinceUpload >= 20 || elapsed) {
            requestUpload()
        }
    }

    private func requestUpload() {
        lastUploadAttempt = .now
        observationsSinceUpload = 0
        onUploadDue()
    }
}
#endif
