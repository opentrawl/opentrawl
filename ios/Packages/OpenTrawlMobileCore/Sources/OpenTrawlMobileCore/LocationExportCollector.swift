import Foundation
import SwiftProtobuf
import TrawlClient

#if canImport(CoreLocation) && os(iOS)
import CoreLocation
import UIKit

public enum LocationAuthorizationSummary: String, Sendable, Equatable {
    case notDetermined
    case deniedOrRestricted
    case whenInUseOnly
    case always
}

/// Non-intrusive, walking-track-grade CoreLocation collector replacing Dawarich.
///
/// Key properties:
/// - Requests `Always` authorization and sets `showsBackgroundLocationIndicator = false`
///   so iOS does NOT display the constant blue Dynamic Island pill.
/// - Single automatic mode: `activityType = .fitness`,
///   `desiredAccuracy = kCLLocationAccuracyBest`, `distanceFilter = 5` metres
///   (roughly 4x denser than Dawarich's ~21 m median) with
///   `pausesLocationUpdatesAutomatically = true` (zero stationary battery drain),
///   paired with `startMonitoringVisits()` and `startMonitoringSignificantLocationChanges()`
///   so departure wakes the app automatically even after auto-pause or termination.
@MainActor
public final class LocationExportCollector: NSObject, CLLocationManagerDelegate {
    private let manager = CLLocationManager()
    private let outbox: DurableStreamIngestOutbox
    private let deviceName: String
    private let onBatchEnqueued: @MainActor () -> Void

    private var bufferedPoints: [Trawl_Location_LocationPoint] = []
    private var bufferedVisits: [Trawl_Location_LocationVisit] = []
    private var lastFlushDate = Date()
    private var isEnabled = false
    private var isPausedBySystem = false

    public var onAuthorizationChanged: (@MainActor (LocationAuthorizationSummary) -> Void)?

    public init(
        outbox: DurableStreamIngestOutbox,
        deviceName: String,
        onBatchEnqueued: @escaping @MainActor () -> Void
    ) {
        self.outbox = outbox
        self.deviceName = deviceName
        self.onBatchEnqueued = onBatchEnqueued
        super.init()
        manager.delegate = self
    }

    public var authorizationSummary: LocationAuthorizationSummary {
        switch manager.authorizationStatus {
        case .notDetermined:
            return .notDetermined
        case .denied, .restricted:
            return .deniedOrRestricted
        case .authorizedWhenInUse:
            return .whenInUseOnly
        case .authorizedAlways:
            return .always
        @unknown default:
            return .notDetermined
        }
    }

    public func requestAlwaysAuthorization() {
        switch manager.authorizationStatus {
        case .notDetermined:
            manager.requestWhenInUseAuthorization()
        case .authorizedWhenInUse:
            manager.requestAlwaysAuthorization()
        case .authorizedAlways, .denied, .restricted:
            break
        @unknown default:
            break
        }
    }

    public func configure(enabled: Bool) {
        let stateChanged = (isEnabled != enabled)
        isEnabled = enabled

        guard enabled else {
            manager.stopUpdatingLocation()
            manager.stopMonitoringVisits()
            manager.stopMonitoringSignificantLocationChanges()
            flushBufferIfNeeded(force: true)
            return
        }

        if manager.authorizationStatus == .notDetermined {
            manager.requestWhenInUseAuthorization()
        } else if manager.authorizationStatus == .authorizedWhenInUse {
            manager.requestAlwaysAuthorization()
        }

        UIDevice.current.isBatteryMonitoringEnabled = true
        manager.activityType = .fitness
        manager.desiredAccuracy = kCLLocationAccuracyBest
        // Only enable background updates once Always authorization is granted;
        // under WhenInUse, iOS ignores showsBackgroundLocationIndicator = false
        // and flashes the constant blue Dynamic Island pill.
        let hasAlwaysAuth = manager.authorizationStatus == .authorizedAlways
        manager.allowsBackgroundLocationUpdates = hasAlwaysAuth
        manager.showsBackgroundLocationIndicator = false
        manager.distanceFilter = 5
        manager.pausesLocationUpdatesAutomatically = true

        if hasAlwaysAuth || manager.authorizationStatus == .authorizedWhenInUse {
            isPausedBySystem = false
            manager.startUpdatingLocation()
        }
        if hasAlwaysAuth {
            manager.startMonitoringVisits()
            manager.startMonitoringSignificantLocationChanges()
        } else {
            manager.stopMonitoringVisits()
            manager.stopMonitoringSignificantLocationChanges()
        }

        if stateChanged {
            flushBufferIfNeeded(force: true)
        }
    }

    public func flushBufferIfNeeded(force: Bool = false) {
        let total = bufferedPoints.count + bufferedVisits.count
        guard total > 0 else { return }
        let elapsed = Date().timeIntervalSince(lastFlushDate)
        guard force || total >= 20 || elapsed >= 60 else { return }
        Task { [weak self] in
            await self?.flushBufferNow()
        }
    }

    public func flushBufferNow() async {
        let total = bufferedPoints.count + bufferedVisits.count
        guard total > 0 else { return }

        let pointsToFlush = bufferedPoints
        let visitsToFlush = bufferedVisits
        bufferedPoints.removeAll(keepingCapacity: true)
        bufferedVisits.removeAll(keepingCapacity: true)
        lastFlushDate = Date()

        let now = Date()
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        formatter.dateFormat = "yyyyMMdd'T'HHmmss'Z'"
        let batchID = "loc-\(formatter.string(from: now))-\(UUID().uuidString.prefix(8).lowercased())"

        var batch = Trawl_Location_LocationExportBatch()
        batch.clientBatchIdentifier = batchID
        batch.deviceName = deviceName
        batch.exportedAt = Google_Protobuf_Timestamp(date: now)
        batch.points = pointsToFlush
        batch.visits = visitsToFlush

        do {
            if !batch.visits.isEmpty {
                let writer = try await outbox.writerID()
                for index in batch.visits.indices {
                    batch.visits[index].visitIdentifier += "-\(writer)"
                }
            }
            _ = try await outbox.enqueue(batch, batchIdentifier: batchID, itemCount: pointsToFlush.count + visitsToFlush.count)
            onBatchEnqueued()
        } catch {
            // Restore buffered points/visits if disk write fails so no
            // walking-track data is silently lost.
            bufferedPoints.insert(contentsOf: pointsToFlush, at: 0)
            bufferedVisits.insert(contentsOf: visitsToFlush, at: 0)
        }
    }

    // MARK: - CLLocationManagerDelegate

    nonisolated public func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        Task { @MainActor in
            let summary = self.authorizationSummary
            self.onAuthorizationChanged?(summary)
            if self.isEnabled {
                if summary == .whenInUseOnly {
                    self.manager.requestAlwaysAuthorization()
                }
                if summary == .always || summary == .whenInUseOnly {
                    self.configure(enabled: self.isEnabled)
                }
            }
        }
    }

    nonisolated public func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        let snapshots = locations.compactMap { loc -> (Date, Double, Double, Double, Double, Double, Double, Double)? in
            guard CLLocationCoordinate2DIsValid(loc.coordinate) else { return nil }
            guard loc.horizontalAccuracy >= 0, loc.horizontalAccuracy <= 200 else { return nil }
            return (
                loc.timestamp,
                loc.coordinate.latitude,
                loc.coordinate.longitude,
                loc.horizontalAccuracy,
                loc.altitude,
                loc.verticalAccuracy,
                loc.speed,
                loc.course
            )
        }
        guard !snapshots.isEmpty else { return }
        Task { @MainActor in
            guard self.isEnabled else { return }
            // When Significant Location Changes wakes the app after iOS auto-paused
            // stationary updates, restart continuous 5m tracking immediately.
            if self.isPausedBySystem {
                self.isPausedBySystem = false
                self.manager.startUpdatingLocation()
            }
            let mode: Trawl_Location_LocationCaptureMode = .passive
            let battery = UIDevice.current.batteryLevel
            let hasBattery = battery >= 0
            for (timestamp, lat, lon, hAcc, alt, vAcc, speed, course) in snapshots {
                var point = Trawl_Location_LocationPoint()
                point.recordedAt = Google_Protobuf_Timestamp(date: timestamp)
                point.latitudeDegrees = lat
                point.longitudeDegrees = lon
                point.horizontalAccuracyMeters = hAcc
                if vAcc >= 0 {
                    point.altitudeMeters = alt
                    point.hasAltitude_p = true
                    point.verticalAccuracyMeters = vAcc
                }
                if speed >= 0 {
                    point.speedMetersPerSecond = speed
                    point.hasSpeed_p = true
                }
                if course >= 0 {
                    point.courseDegrees = course
                    point.hasCourse_p = true
                }
                point.captureMode = mode
                point.sourceName = self.deviceName
                if hasBattery {
                    point.batteryLevel = Double(battery)
                    point.hasBatteryLevel_p = true
                }
                self.bufferedPoints.append(point)
            }
            self.flushBufferIfNeeded(force: false)
        }
    }

    nonisolated public func locationManager(_ manager: CLLocationManager, didVisit visit: CLVisit) {
        guard CLLocationCoordinate2DIsValid(visit.coordinate) else { return }
        let lat = visit.coordinate.latitude
        let lon = visit.coordinate.longitude
        let hAcc = max(visit.horizontalAccuracy, 0)
        let arrivalDate = visit.arrivalDate
        let departureDate = visit.departureDate
        Task { @MainActor in
            guard self.isEnabled else { return }
            var protoVisit = Trawl_Location_LocationVisit()
            // Core Location can revise the coordinate when reporting departure.
            if arrivalDate != .distantPast {
                protoVisit.arrivalAt = Google_Protobuf_Timestamp(date: arrivalDate)
                protoVisit.visitIdentifier = "visit-\(protoVisit.arrivalAt.seconds)-\(protoVisit.arrivalAt.nanos)"
            }
            if departureDate != .distantFuture {
                protoVisit.departureAt = Google_Protobuf_Timestamp(date: departureDate)
                if !protoVisit.hasArrivalAt {
                    protoVisit.visitIdentifier = "departure-\(protoVisit.departureAt.seconds)-\(protoVisit.departureAt.nanos)"
                }
            }
            protoVisit.latitudeDegrees = lat
            protoVisit.longitudeDegrees = lon
            protoVisit.horizontalAccuracyMeters = hAcc
            protoVisit.sourceName = self.deviceName
            self.bufferedVisits.append(protoVisit)
            // Departure from a visit also wakes passive 5m tracking immediately.
            if departureDate != .distantFuture {
                self.isPausedBySystem = false
                self.manager.startUpdatingLocation()
            }
            self.flushBufferIfNeeded(force: true)
        }
    }

    nonisolated public func locationManagerDidPauseLocationUpdates(_ manager: CLLocationManager) {
        Task { @MainActor in
            self.isPausedBySystem = true
            self.flushBufferIfNeeded(force: true)
        }
    }

    nonisolated public func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        // Ignore transient kCLErrorLocationUnknown; CoreLocation retries automatically.
    }
}
#endif
