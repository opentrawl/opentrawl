#if canImport(CoreLocation) && os(iOS)
import CoreLocation
import Foundation
import SwiftProtobuf
import TrawlClient
import UIKit

@MainActor
func locationPoint(from location: CLLocation, deviceName: String) -> Trawl_Location_LocationPoint? {
    let receivedAt = Date()
    guard CLLocationCoordinate2DIsValid(location.coordinate) else { return nil }

    var point = Trawl_Location_LocationPoint()
    point.callbackReceivedAt = Google_Protobuf_Timestamp(date: receivedAt)
    point.recordedAt = Google_Protobuf_Timestamp(date: location.timestamp)
    point.captureMode = .passive
    point.sourceName = deviceName
    point.latitudeDegrees = location.coordinate.latitude
    point.longitudeDegrees = location.coordinate.longitude
    if location.horizontalAccuracy.isFinite {
        point.horizontalAccuracyMeters = location.horizontalAccuracy
    }
    if location.verticalAccuracy.isFinite {
        point.verticalAccuracyMeters = location.verticalAccuracy
    }
    if location.altitude.isFinite {
        point.altitudeMeters = location.altitude
        point.hasAltitude_p = true
    }
    if location.ellipsoidalAltitude.isFinite {
        point.ellipsoidalAltitudeMeters = location.ellipsoidalAltitude
    }
    if location.speed.isFinite {
        point.speedMetersPerSecond = location.speed
        point.hasSpeed_p = true
    }
    if location.speedAccuracy.isFinite {
        point.speedAccuracyMetersPerSecond = location.speedAccuracy
    }
    if location.course.isFinite {
        point.courseDegrees = location.course
        point.hasCourse_p = true
    }
    if location.courseAccuracy.isFinite {
        point.courseAccuracyDegrees = location.courseAccuracy
    }
    if let floor = location.floor {
        point.floorLevel = Int64(floor.level)
    }
    if let source = location.sourceInformation {
        point.isSimulatedBySoftware = source.isSimulatedBySoftware
        point.isProducedByAccessory = source.isProducedByAccessory
    }
    let battery = UIDevice.current.batteryLevel
    if battery >= 0 {
        point.batteryLevel = Double(battery)
        point.hasBatteryLevel_p = true
    }
    return point
}

func locationVisit(from visit: CLVisit, deviceName: String) -> Trawl_Location_LocationVisit? {
    let receivedAt = Date()
    guard CLLocationCoordinate2DIsValid(visit.coordinate) else { return nil }

    var observation = Trawl_Location_LocationVisit()
    observation.callbackReceivedAt = Google_Protobuf_Timestamp(date: receivedAt)
    observation.sourceName = deviceName
    observation.latitudeDegrees = visit.coordinate.latitude
    observation.longitudeDegrees = visit.coordinate.longitude
    if visit.horizontalAccuracy.isFinite {
        observation.horizontalAccuracyMeters = visit.horizontalAccuracy
    }
    // Core Location can revise the coordinate when reporting departure.
    if visit.arrivalDate != .distantPast {
        observation.arrivalAt = Google_Protobuf_Timestamp(date: visit.arrivalDate)
        observation.visitIdentifier = "visit-\(observation.arrivalAt.seconds)-\(observation.arrivalAt.nanos)"
    }
    if visit.departureDate != .distantFuture {
        observation.departureAt = Google_Protobuf_Timestamp(date: visit.departureDate)
        if !observation.hasArrivalAt {
            observation.visitIdentifier = "departure-\(observation.departureAt.seconds)-\(observation.departureAt.nanos)"
        }
    }
    guard observation.hasArrivalAt || observation.hasDepartureAt else { return nil }
    return observation
}
#endif
