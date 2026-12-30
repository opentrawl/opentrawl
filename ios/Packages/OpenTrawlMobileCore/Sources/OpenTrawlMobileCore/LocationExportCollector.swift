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
    private var sessionDiagnostics: Task<Void, Never>?
    private var lastSessionDiagnostic: ServiceSessionDiagnosticFlags?
    private var isMonitoringAlwaysServices = false
    private var updates: Task<Void, Never>?
    private var isEnabled = false
    private var segment = UUID()
    private var observationsSinceUpload = 0
    private var lastUploadAttempt: ContinuousClock.Instant?
    private var previousLiveFlags: LiveUpdateDiagnosticFlags?
    private var loggedFirstFixInEpisode = false
    private var loggedFreshFixInEpisode = false
    private var lastLoggedAuthorization: String?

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

    private var authorizationLogLabel: String {
        let auth: String
        switch manager.authorizationStatus {
        case .notDetermined: auth = "notDetermined"
        case .restricted: auth = "restricted"
        case .denied: auth = "denied"
        case .authorizedWhenInUse: auth = "whenInUse"
        case .authorizedAlways: auth = "always"
        @unknown default: auth = "unknown"
        }
        let accuracy = manager.accuracyAuthorization == .fullAccuracy ? "full" : "reduced"
        return "\(auth)/\(accuracy)"
    }

    private var applicationStateLogLabel: String {
        switch UIApplication.shared.applicationState {
        case .active: "active"
        case .inactive: "inactive"
        case .background: "background"
        @unknown default: "unknown"
        }
    }

    public func configure(enabled: Bool) {
        isEnabled = enabled
        if enabled && authorizationSummary == .notDetermined {
            manager.requestWhenInUseAuthorization()
        }
        updateSession()
    }

    public func handleApplicationDidBecomeActive() {
        guard isEnabled else { return }
        if session != nil,
           UIApplication.shared.applicationState != .background,
           lastSessionDiagnostic?.contains(.insufficientlyInUse) == true {
            invalidateServiceSession()
            Task {
                await diagnosticLog.record(
                    category: "location",
                    message: "session recreated in active state auth=\(authorizationLogLabel)"
                )
            }
        }
        updateSession()
    }

    public func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        onAuthorizationChanged?(authorizationSummary)
        let label = authorizationLogLabel
        if label != lastLoggedAuthorization {
            lastLoggedAuthorization = label
            let appState = applicationStateLogLabel
            Task {
                await diagnosticLog.record(
                    category: "location",
                    message: "authorization auth=\(label) app=\(appState)"
                )
            }
        }
        if isEnabled { updateSession() }
    }

    private func invalidateServiceSession() {
        sessionDiagnostics?.cancel()
        sessionDiagnostics = nil
        lastSessionDiagnostic = nil
        session?.invalidate()
        session = nil
    }

    private func startServiceSessionIfNeeded() {
        guard session == nil else { return }
        let serviceSession = CLServiceSession(authorization: .always)
        session = serviceSession
        sessionDiagnostics = Task { [weak self, serviceSession] in
            do {
                for try await diagnostic in serviceSession.diagnostics {
                    guard !Task.isCancelled, let self else { return }
                    let flags = ServiceSessionDiagnosticFlags(diagnostic)
                    if flags != self.lastSessionDiagnostic {
                        self.lastSessionDiagnostic = flags
                        await self.diagnosticLog.record(
                            category: "location",
                            message: "session \(flags.summary) auth=\(self.authorizationLogLabel) app=\(self.applicationStateLogLabel)"
                        )
                    }
                }
                if !Task.isCancelled, let self {
                    await self.diagnosticLog.record(
                        category: "location",
                        message: "session diagnostics ended app=\(self.applicationStateLogLabel)"
                    )
                }
            } catch {
                if !Task.isCancelled, let self {
                    await self.diagnosticLog.record(
                        category: "location",
                        message: "session diagnostics error=\((error as NSError).code) app=\(self.applicationStateLogLabel)"
                    )
                }
            }
        }
    }

    private func updateSession() {
        guard isEnabled, authorizationSummary == .always || authorizationSummary == .whenInUseOnly else {
            let hadActiveStream = updates != nil || session != nil
            updates?.cancel()
            updates = nil
            invalidateServiceSession()
            if isMonitoringAlwaysServices {
                manager.stopMonitoringVisits()
                manager.stopMonitoringSignificantLocationChanges()
                isMonitoringAlwaysServices = false
            }
            previousLiveFlags = nil
            loggedFirstFixInEpisode = false
            loggedFreshFixInEpisode = false
            segment = UUID()
            if hadActiveStream {
                let auth = authorizationLogLabel
                let appState = applicationStateLogLabel
                Task {
                    await diagnosticLog.record(
                        category: "location",
                        message: "stopped enabled=\(isEnabled) auth=\(auth) app=\(appState)"
                    )
                }
            }
            if observationsSinceUpload > 0 { requestUpload() }
            return
        }

        // Retake the previously enabled session at launch, including a Core
        // Location relaunch. Never restart GPS from a network callback.
        startServiceSessionIfNeeded()
        if authorizationSummary == .always {
            if !isMonitoringAlwaysServices {
                manager.startMonitoringVisits()
                manager.startMonitoringSignificantLocationChanges()
                isMonitoringAlwaysServices = true
            }
        } else if isMonitoringAlwaysServices {
            manager.stopMonitoringVisits()
            manager.stopMonitoringSignificantLocationChanges()
            isMonitoringAlwaysServices = false
        }
        guard updates == nil else { return }
        UIDevice.current.isBatteryMonitoringEnabled = true
        let auth = authorizationLogLabel
        let appState = applicationStateLogLabel
        let visitsEnabled = authorizationSummary == .always
        updates = Task { [weak self] in
            defer { if !Task.isCancelled { self?.updates = nil } }
            await self?.diagnosticLog.record(
                category: "location",
                message: "live stream started auth=\(auth) visits=\(visitsEnabled) app=\(appState)"
            )
            do {
                for try await update in CLLocationUpdate.liveUpdates() {
                    guard !Task.isCancelled, let self else { return }
                    await self.accept(update)
                }
                if !Task.isCancelled, let self {
                    await self.diagnosticLog.record(
                        category: "location",
                        message: "live stream ended app=\(self.applicationStateLogLabel)"
                    )
                }
            } catch {
                if !Task.isCancelled, let self {
                    await self.diagnosticLog.record(
                        category: "location",
                        message: "live stream stopped error=\((error as NSError).code) app=\(self.applicationStateLogLabel)"
                    )
                }
            }
        }
    }

    private struct ServiceSessionDiagnosticFlags: OptionSet, Equatable {
        let rawValue: UInt16

        static let authorizationDenied = Self(rawValue: 1 << 0)
        static let authorizationDeniedGlobally = Self(rawValue: 1 << 1)
        static let authorizationRestricted = Self(rawValue: 1 << 2)
        static let insufficientlyInUse = Self(rawValue: 1 << 3)
        static let fullAccuracyDenied = Self(rawValue: 1 << 4)
        static let alwaysAuthorizationDenied = Self(rawValue: 1 << 5)
        static let serviceSessionRequired = Self(rawValue: 1 << 6)
        static let authorizationRequestInProgress = Self(rawValue: 1 << 7)

        init(rawValue: UInt16) {
            self.rawValue = rawValue
        }

        init(_ diagnostic: CLServiceSession.Diagnostic) {
            var value: UInt16 = 0
            if diagnostic.authorizationDenied { value |= Self.authorizationDenied.rawValue }
            if diagnostic.authorizationDeniedGlobally { value |= Self.authorizationDeniedGlobally.rawValue }
            if diagnostic.authorizationRestricted { value |= Self.authorizationRestricted.rawValue }
            if diagnostic.insufficientlyInUse { value |= Self.insufficientlyInUse.rawValue }
            if diagnostic.fullAccuracyDenied { value |= Self.fullAccuracyDenied.rawValue }
            if diagnostic.alwaysAuthorizationDenied { value |= Self.alwaysAuthorizationDenied.rawValue }
            if diagnostic.serviceSessionRequired { value |= Self.serviceSessionRequired.rawValue }
            if diagnostic.authorizationRequestInProgress { value |= Self.authorizationRequestInProgress.rawValue }
            self.rawValue = value
        }

        var summary: String {
            var parts: [String] = []
            if contains(.authorizationDenied) { parts.append("denied") }
            if contains(.authorizationDeniedGlobally) { parts.append("deniedGlobally") }
            if contains(.authorizationRestricted) { parts.append("restricted") }
            if contains(.insufficientlyInUse) { parts.append("insufficientlyInUse") }
            if contains(.fullAccuracyDenied) { parts.append("fullAccuracyDenied") }
            if contains(.alwaysAuthorizationDenied) { parts.append("alwaysAuthorizationDenied") }
            if contains(.serviceSessionRequired) { parts.append("serviceSessionRequired") }
            if contains(.authorizationRequestInProgress) { parts.append("authInProgress") }
            return parts.isEmpty ? "ok" : parts.joined(separator: ",")
        }
    }

    private struct LiveUpdateDiagnosticFlags: OptionSet, Equatable {
        let rawValue: UInt16

        static let authorizationDenied = Self(rawValue: 1 << 0)
        static let authorizationDeniedGlobally = Self(rawValue: 1 << 1)
        static let authorizationRestricted = Self(rawValue: 1 << 2)
        static let stationary = Self(rawValue: 1 << 3)
        static let insufficientlyInUse = Self(rawValue: 1 << 4)
        static let locationUnavailable = Self(rawValue: 1 << 5)
        static let accuracyLimited = Self(rawValue: 1 << 6)
        static let serviceSessionRequired = Self(rawValue: 1 << 7)
        static let authorizationRequestInProgress = Self(rawValue: 1 << 8)

        init(rawValue: UInt16) {
            self.rawValue = rawValue
        }

        init(_ update: CLLocationUpdate) {
            var value: UInt16 = 0
            if update.authorizationDenied { value |= Self.authorizationDenied.rawValue }
            if update.authorizationDeniedGlobally { value |= Self.authorizationDeniedGlobally.rawValue }
            if update.authorizationRestricted { value |= Self.authorizationRestricted.rawValue }
            if update.stationary { value |= Self.stationary.rawValue }
            if update.insufficientlyInUse { value |= Self.insufficientlyInUse.rawValue }
            if update.locationUnavailable { value |= Self.locationUnavailable.rawValue }
            if update.accuracyLimited { value |= Self.accuracyLimited.rawValue }
            if update.serviceSessionRequired { value |= Self.serviceSessionRequired.rawValue }
            if update.authorizationRequestInProgress { value |= Self.authorizationRequestInProgress.rawValue }
            self.rawValue = value
        }

        var interruptsContinuousTracking: Bool {
            !subtracting([.accuracyLimited]).isEmpty
        }

        var summary: String {
            var parts: [String] = []
            if contains(.authorizationDenied) { parts.append("denied") }
            if contains(.authorizationDeniedGlobally) { parts.append("deniedGlobally") }
            if contains(.authorizationRestricted) { parts.append("restricted") }
            if contains(.insufficientlyInUse) { parts.append("insufficientlyInUse") }
            if contains(.stationary) { parts.append("stationary") }
            if contains(.accuracyLimited) { parts.append("accuracyLimited") }
            if contains(.locationUnavailable) { parts.append("unavailable") }
            if contains(.serviceSessionRequired) { parts.append("serviceSessionRequired") }
            if contains(.authorizationRequestInProgress) { parts.append("authInProgress") }
            return parts.isEmpty ? "tracking" : parts.joined(separator: ",")
        }
    }

    private func locationDiagnosticSummary(_ location: CLLocation?) -> String {
        guard let location else { return "loc=none" }
        let ageSeconds = max(0, Int(Date().timeIntervalSince(location.timestamp).rounded()))
        let accuracyText = location.horizontalAccuracy.isFinite
            ? "\(Int(location.horizontalAccuracy.rounded()))m"
            : "unknown"
        return "loc=age:\(ageSeconds)s acc:\(accuracyText)"
    }

    private func accept(_ update: CLLocationUpdate) async {
        let points = update.location.flatMap { locationPoint(from: $0, deviceName: deviceName) }
        let flags = LiveUpdateDiagnosticFlags(update)
        let changed = flags != previousLiveFlags
        let fixAgeSeconds = update.location.map { Date().timeIntervalSince($0.timestamp) }
        if changed {
            if let previousLiveFlags, previousLiveFlags.interruptsContinuousTracking, !flags.interruptsContinuousTracking {
                segment = UUID()
            }
            previousLiveFlags = flags
            loggedFirstFixInEpisode = update.location != nil
            loggedFreshFixInEpisode = fixAgeSeconds.map { $0 < 30 } ?? false
            await diagnosticLog.record(
                category: "location",
                message: "live state=\(flags.summary) \(locationDiagnosticSummary(update.location)) app=\(applicationStateLogLabel)"
            )
        } else if let location = update.location {
            let isFresh = (fixAgeSeconds ?? .infinity) < 30
            if !loggedFirstFixInEpisode {
                loggedFirstFixInEpisode = true
                loggedFreshFixInEpisode = isFresh
                await diagnosticLog.record(
                    category: "location",
                    message: "live firstFix \(locationDiagnosticSummary(location)) app=\(applicationStateLogLabel)"
                )
            } else if !loggedFreshFixInEpisode, isFresh {
                loggedFreshFixInEpisode = true
                await diagnosticLog.record(
                    category: "location",
                    message: "live freshFix \(locationDiagnosticSummary(location)) app=\(applicationStateLogLabel)"
                )
            }
        }
        await persist(
            points: points.map { [$0] } ?? [],
            segmentIdentifier: segment.uuidString,
            flush: changed && flags.interruptsContinuousTracking
        )
    }

    // Significant-change and visit events can arrive independently of the
    // live sequence. Preserve the observations even while the sequence pauses.
    public func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard isEnabled else { return }
        let points = locations.compactMap { locationPoint(from: $0, deviceName: deviceName) }
        let summary = locationDiagnosticSummary(locations.last)
        let appState = applicationStateLogLabel
        let segmentIdentifier = previousLiveFlags?.interruptsContinuousTracking == false ? segment.uuidString : UUID().uuidString
        Task {
            await diagnosticLog.record(
                category: "location",
                message: "slc count=\(points.count) \(summary) app=\(appState)"
            )
            await persist(points: points, segmentIdentifier: segmentIdentifier, flush: true)
        }
    }

    public func locationManager(_ manager: CLLocationManager, didVisit visit: CLVisit) {
        guard isEnabled, let observation = locationVisit(from: visit, deviceName: deviceName) else { return }
        let appState = applicationStateLogLabel
        Task {
            await diagnosticLog.record(
                category: "location",
                message: "visit arrival=\(observation.hasArrivalAt) departure=\(observation.hasDepartureAt) app=\(appState)"
            )
            await persist(visits: [observation], segmentIdentifier: segment.uuidString, flush: true)
        }
    }

    public func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        let nsError = error as NSError
        let appState = applicationStateLogLabel
        Task {
            await diagnosticLog.record(
                category: "location",
                message: "manager error=\(nsError.domain)#\(nsError.code) app=\(appState)"
            )
        }
    }

    private func persist(
        points: [Trawl_Location_LocationPoint] = [],
        visits: [Trawl_Location_LocationVisit] = [],
        segmentIdentifier: String,
        flush: Bool
    ) async {
        if !points.isEmpty || !visits.isEmpty {
            var observations = Trawl_Location_LocationExportBatch()
            observations.deviceName = deviceName
            observations.points = points
            for index in observations.points.indices {
                observations.points[index].trackSegmentIdentifier = segmentIdentifier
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
